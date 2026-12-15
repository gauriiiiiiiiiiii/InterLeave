// Package catalog describes the parts of a database schema that decide whether
// a race is possible: which columns identify a row.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Schema maps table names to tables. Names carry the schema unless it is public.
type Schema map[string]*Table

type Table struct {
	Columns []string `json:"columns"`
	// Unique lists the column sets of plain unique indexes, primary keys
	// included. Partial and expression indexes are left out, because they
	// don't make every row unique.
	Unique [][]string `json:"unique"`
}

const columnsQuery = `
SELECT CASE n.nspname WHEN 'public' THEN '' ELSE n.nspname || '.' END || c.relname,
       array_agg(a.attname::text ORDER BY a.attnum)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
GROUP BY 1`

// indkey also holds INCLUDE columns, which don't take part in uniqueness;
// indnkeyatts is the number of real key columns. attnum 0 is an expression.
const uniqueQuery = `
SELECT CASE n.nspname WHEN 'public' THEN '' ELSE n.nspname || '.' END || c.relname,
       array_agg(a.attname::text ORDER BY k.position)
FROM pg_index i
JOIN pg_class c ON c.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, position)
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
WHERE i.indisunique AND i.indisvalid AND i.indpred IS NULL AND NOT 0 = ANY(i.indkey::int2[])
  AND k.position <= i.indnkeyatts AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%'
GROUP BY 1, i.indexrelid
ORDER BY 1, 2`

// Load reads the schema from a running database.
func Load(ctx context.Context, databaseURL string) (Schema, error) {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)

	schema := Schema{}
	err = eachRow(ctx, conn, columnsQuery, func(table string, columns []string) {
		schema[table] = &Table{Columns: columns}
	})
	if err != nil {
		return nil, fmt.Errorf("reading columns: %w", err)
	}
	err = eachRow(ctx, conn, uniqueQuery, func(table string, columns []string) {
		if t := schema[table]; t != nil {
			t.Unique = append(t.Unique, columns)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("reading unique indexes: %w", err)
	}
	return schema, nil
}

func eachRow(ctx context.Context, conn *pgx.Conn, query string, add func(string, []string)) error {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return err
	}
	var table string
	var columns []string
	_, err = pgx.ForEachRow(rows, []any{&table, &columns}, func() error {
		add(table, slices.Clone(columns))
		return nil
	})
	return err
}

// ReadFile loads a schema that WriteFile saved.
func ReadFile(path string) (Schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Schema
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s Schema) WriteFile(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// UniqueKeys returns the column sets that identify a row of table.
func (s Schema) UniqueKeys(table string) [][]string {
	if t := s[table]; t != nil {
		return t.Unique
	}
	return nil
}

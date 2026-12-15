// Package sqlparse extracts what a statement reads, writes and locks. It uses
// Postgres's own parser and only claims to understand single-table statements.
package sqlparse

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type Kind string

const (
	Select     Kind = "select"
	Insert     Kind = "insert"
	Update     Kind = "update"
	Delete     Kind = "delete"
	Begin      Kind = "begin"
	End        Kind = "end" // COMMIT or ROLLBACK
	Savepoint  Kind = "savepoint"
	SetTxn     Kind = "set_txn"     // isolation level of this transaction
	SetSession Kind = "set_session" // isolation level of later transactions
	Other      Kind = "other"       // does not touch table rows as far as we can tell
	Unknown    Kind = "unknown"     // may touch rows in a way we don't understand
)

// Star stands for all columns of a table.
const Star = "*"

// Statement describes one SQL statement. Column lists are sorted.
type Statement struct {
	Kind        Kind   `json:"kind"`
	SQL         string `json:"sql"`                   // without the request tag
	Fingerprint string `json:"fingerprint,omitempty"` // same for statements that differ only in values
	Reason      string `json:"reason,omitempty"`      // why Kind is Unknown
	Table       string `json:"table,omitempty"`       // without the schema if that is public

	Read  []string `json:"read,omitempty"`  // columns whose values the statement uses or returns
	Where []string `json:"where,omitempty"` // columns in the WHERE clause
	Write []string `json:"write,omitempty"` // columns written
	// Atomic lists written columns whose new value is computed from the current
	// one inside the statement, as in SET stock = stock - 1.
	Atomic []string `json:"atomic,omitempty"`
	// Keys are the col = value conditions that every matched row satisfies.
	Keys     map[string]Operand   `json:"-"`
	Inserted []map[string]Operand `json:"-"`              // known values of each inserted row
	Outputs  map[string]string    `json:"-"`              // result column name -> table column
	Lock     string               `json:"lock,omitempty"` // FOR ... strength of a SELECT, e.g. "update"
	// ChecksExistence marks SELECT count(*) and SELECT EXISTS(...), where
	// "nothing found" is a row holding 0 or false instead of no row.
	ChecksExistence bool   `json:"checks_existence,omitempty"`
	Isolation       string `json:"-"`
}

// IsData reports whether the statement reads or writes rows.
func (s Statement) IsData() bool {
	switch s.Kind {
	case Select, Insert, Update, Delete, Unknown:
		return true
	}
	return false
}

// Operand is a value in a statement: a literal or a parameter ($1 is Param 1).
type Operand struct {
	Param   int
	Literal string
}

func (o Operand) String() string {
	if o.Param > 0 {
		return "$" + strconv.Itoa(o.Param)
	}
	return "'" + o.Literal + "'"
}

// Parse describes the statement at position part of sql, which may hold
// several statements separated by semicolons.
func Parse(sql string, part int) Statement {
	_, sql = ParseTag(sql)
	if strings.TrimSpace(sql) == "" {
		return Statement{Kind: Unknown, Reason: "no SQL"}
	}
	tree, err := pg.Parse(sql)
	if err != nil {
		return Statement{Kind: Unknown, SQL: sql, Reason: "syntax error"}
	}
	if part >= len(tree.Stmts) {
		return Statement{Kind: Unknown, SQL: sql, Reason: "no such statement"}
	}
	raw := tree.Stmts[part]
	s := extract(raw.Stmt)
	s.SQL = cutStatement(sql, raw)
	if s.Fingerprint, err = pg.Fingerprint(s.SQL); err != nil {
		s.Fingerprint = s.SQL
	}
	for _, list := range []*[]string{&s.Read, &s.Where, &s.Write, &s.Atomic} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return s
}

// Count returns how many statements sql holds, or 0 if it is not valid.
func Count(sql string) int {
	tree, err := pg.Parse(sql)
	if err != nil {
		return 0
	}
	return len(tree.Stmts)
}

func cutStatement(sql string, raw *pg.RawStmt) string {
	start, end := int(raw.StmtLocation), len(sql)
	if raw.StmtLen > 0 {
		end = start + int(raw.StmtLen)
	}
	return strings.TrimSpace(sql[start:end])
}

func unknown(reason string) Statement { return Statement{Kind: Unknown, Reason: reason} }

func extract(node *pg.Node) Statement {
	switch n := node.GetNode().(type) {
	case *pg.Node_SelectStmt:
		return extractSelect(n.SelectStmt)
	case *pg.Node_InsertStmt:
		return extractInsert(n.InsertStmt)
	case *pg.Node_UpdateStmt:
		return extractUpdate(n.UpdateStmt)
	case *pg.Node_DeleteStmt:
		return extractDelete(n.DeleteStmt)
	case *pg.Node_TransactionStmt:
		return extractTransaction(n.TransactionStmt)
	case *pg.Node_VariableSetStmt:
		return extractSet(n.VariableSetStmt)
	case *pg.Node_MergeStmt:
		return unknown("MERGE")
	case *pg.Node_ExecuteStmt:
		return unknown("SQL-level EXECUTE")
	case *pg.Node_CallStmt, *pg.Node_DoStmt:
		return unknown("procedure")
	}
	return Statement{Kind: Other}
}

func extractSelect(sel *pg.SelectStmt) Statement {
	if inner := existsQuery(sel); inner != nil {
		s := extractSelect(inner)
		s.ChecksExistence, s.Outputs = true, nil
		return s
	}
	if sel.Op != pg.SetOperation_SETOP_NONE {
		return unknown("set operation")
	}
	if sel.WithClause != nil {
		return unknown("WITH")
	}
	if len(sel.FromClause) == 0 {
		if hasSubquery(sel) {
			return unknown("subquery")
		}
		return Statement{Kind: Other}
	}
	if len(sel.FromClause) > 1 {
		return unknown("join")
	}
	var table *pg.RangeVar
	switch from := sel.FromClause[0].GetNode().(type) {
	case *pg.Node_RangeVar:
		table = from.RangeVar
	case *pg.Node_JoinExpr:
		return unknown("join")
	case *pg.Node_RangeFunction:
		return unknown("function in FROM")
	default:
		return unknown("subquery")
	}
	if hasSubquery(sel) {
		return unknown("subquery")
	}
	s := Statement{
		Kind: Select, Table: tableName(table), Read: columnsIn(sel), Where: columnsIn(sel.WhereClause),
		Keys: equalities(sel.WhereClause), Outputs: outputs(sel.TargetList),
	}
	s.ChecksExistence = isCount(sel)
	for _, l := range sel.LockingClause {
		s.Lock = lockStrength(l.GetLockingClause().GetStrength())
	}
	return s
}

// outputs maps the names of result columns to the table columns they show.
func outputs(targets []*pg.Node) map[string]string {
	columns := map[string]string{}
	for _, target := range targets {
		res := target.GetResTarget()
		if column := columnName(res.GetVal()); column != "" {
			name := column
			if res.Name != "" {
				name = res.Name
			}
			columns[name] = column
		}
	}
	return columns
}

// existsQuery returns q for SELECT EXISTS(q).
func existsQuery(sel *pg.SelectStmt) *pg.SelectStmt {
	if len(sel.FromClause) != 0 || len(sel.TargetList) != 1 {
		return nil
	}
	link := sel.TargetList[0].GetResTarget().GetVal().GetSubLink()
	if link.GetSubLinkType() != pg.SubLinkType_EXISTS_SUBLINK {
		return nil
	}
	return link.GetSubselect().GetSelectStmt()
}

func isCount(sel *pg.SelectStmt) bool {
	if len(sel.TargetList) != 1 || len(sel.GroupClause) > 0 {
		return false
	}
	names := sel.TargetList[0].GetResTarget().GetVal().GetFuncCall().GetFuncname()
	return len(names) > 0 && names[len(names)-1].GetString_().GetSval() == "count"
}

func lockStrength(l pg.LockClauseStrength) string {
	switch l {
	case pg.LockClauseStrength_LCS_FORKEYSHARE:
		return "key share"
	case pg.LockClauseStrength_LCS_FORSHARE:
		return "share"
	case pg.LockClauseStrength_LCS_FORNOKEYUPDATE:
		return "no key update"
	}
	return "update"
}

func extractUpdate(u *pg.UpdateStmt) Statement {
	switch {
	case u.WithClause != nil:
		return unknown("WITH")
	case len(u.FromClause) > 0:
		return unknown("join")
	case hasSubquery(u):
		return unknown("subquery")
	}
	s := Statement{Kind: Update, Table: tableName(u.Relation), Where: columnsIn(u.WhereClause), Keys: equalities(u.WhereClause)}
	for _, target := range u.TargetList {
		res := target.GetResTarget()
		used := columnsIn(res.GetVal())
		s.Write = append(s.Write, res.GetName())
		s.Read = append(s.Read, used...)
		if slices.Contains(used, res.GetName()) {
			s.Atomic = append(s.Atomic, res.GetName())
		}
	}
	s.Read = append(s.Read, columnsInAll(u.ReturningList)...)
	return s
}

func extractDelete(d *pg.DeleteStmt) Statement {
	switch {
	case d.WithClause != nil:
		return unknown("WITH")
	case len(d.UsingClause) > 0:
		return unknown("join")
	case hasSubquery(d):
		return unknown("subquery")
	}
	return Statement{
		Kind: Delete, Table: tableName(d.Relation), Write: []string{Star}, Read: columnsInAll(d.ReturningList),
		Where: columnsIn(d.WhereClause), Keys: equalities(d.WhereClause),
	}
}

func extractInsert(ins *pg.InsertStmt) Statement {
	if ins.WithClause != nil {
		return unknown("WITH")
	}
	values := ins.SelectStmt.GetSelectStmt()
	if values != nil && len(values.ValuesLists) == 0 {
		return unknown("INSERT from SELECT")
	}
	if hasSubquery(ins) {
		return unknown("subquery")
	}
	s := Statement{Kind: Insert, Table: tableName(ins.Relation), Read: columnsInAll(ins.ReturningList), Outputs: outputs(ins.ReturningList)}
	for _, c := range ins.Cols {
		s.Write = append(s.Write, c.GetResTarget().GetName())
	}
	if len(s.Write) == 0 {
		s.Write = []string{Star} // the values' columns depend on the schema
		return s
	}
	for _, list := range values.GetValuesLists() {
		row := map[string]Operand{}
		for i, item := range list.GetList().GetItems() {
			if v, ok := operand(item); ok && i < len(ins.Cols) {
				row[ins.Cols[i].GetResTarget().GetName()] = v
			}
		}
		s.Inserted = append(s.Inserted, row)
	}
	return s
}

func extractTransaction(t *pg.TransactionStmt) Statement {
	switch t.Kind {
	case pg.TransactionStmtKind_TRANS_STMT_BEGIN, pg.TransactionStmtKind_TRANS_STMT_START:
		return Statement{Kind: Begin, Isolation: isolationOption(t.Options)}
	case pg.TransactionStmtKind_TRANS_STMT_COMMIT, pg.TransactionStmtKind_TRANS_STMT_ROLLBACK:
		return Statement{Kind: End}
	case pg.TransactionStmtKind_TRANS_STMT_SAVEPOINT, pg.TransactionStmtKind_TRANS_STMT_RELEASE,
		pg.TransactionStmtKind_TRANS_STMT_ROLLBACK_TO:
		return Statement{Kind: Savepoint}
	}
	return Statement{Kind: Other}
}

func extractSet(v *pg.VariableSetStmt) Statement {
	switch v.Name {
	case "TRANSACTION":
		return Statement{Kind: SetTxn, Isolation: isolationOption(v.Args)}
	case "SESSION CHARACTERISTICS":
		return Statement{Kind: SetSession, Isolation: isolationOption(v.Args)}
	case "transaction_isolation", "default_transaction_isolation":
		if len(v.Args) == 1 {
			kind := SetSession
			if v.Name == "transaction_isolation" {
				kind = SetTxn
			}
			return Statement{Kind: kind, Isolation: strings.ToLower(v.Args[0].GetAConst().GetSval().GetSval())}
		}
	}
	return Statement{Kind: Other}
}

func isolationOption(options []*pg.Node) string {
	for _, o := range options {
		if def := o.GetDefElem(); def.GetDefname() == "transaction_isolation" {
			return def.Arg.GetAConst().GetSval().GetSval()
		}
	}
	return ""
}

func tableName(r *pg.RangeVar) string {
	if r.Schemaname == "" || r.Schemaname == "public" {
		return r.Relname
	}
	return r.Schemaname + "." + r.Relname
}

// equalities returns the col = value conditions that are joined by AND at the
// top level. Anything else can only narrow the result further, so it is ignored.
func equalities(where *pg.Node) map[string]Operand {
	keys := map[string]Operand{}
	if b := where.GetBoolExpr(); b.GetBoolop() == pg.BoolExprType_AND_EXPR {
		for _, arg := range b.Args {
			maps.Copy(keys, equalities(arg))
		}
		return keys
	}
	e := where.GetAExpr()
	if e == nil || len(e.Name) != 1 || e.Name[0].GetString_().GetSval() != "=" {
		return keys
	}
	left, right := e.Lexpr, e.Rexpr
	switch e.Kind {
	case pg.A_Expr_Kind_AEXPR_OP:
		if columnName(left) == "" {
			left, right = right, left
		}
	case pg.A_Expr_Kind_AEXPR_IN:
		items := right.GetList().GetItems()
		if len(items) != 1 {
			return keys
		}
		right = items[0]
	default:
		return keys
	}
	column := columnName(left)
	if v, ok := operand(right); ok && column != "" {
		keys[column] = v
	}
	return keys
}

// operand reads a literal or parameter, with or without a cast.
func operand(node *pg.Node) (Operand, bool) {
	switch n := node.GetNode().(type) {
	case *pg.Node_ParamRef:
		return Operand{Param: int(n.ParamRef.Number)}, n.ParamRef.Number > 0
	case *pg.Node_TypeCast:
		return operand(n.TypeCast.Arg)
	case *pg.Node_AConst:
		return literal(n.AConst)
	}
	return Operand{}, false
}

func literal(c *pg.A_Const) (Operand, bool) {
	switch v := c.GetVal().(type) {
	case *pg.A_Const_Ival:
		return Operand{Literal: strconv.Itoa(int(v.Ival.Ival))}, true
	case *pg.A_Const_Fval:
		return Operand{Literal: v.Fval.Fval}, true
	case *pg.A_Const_Boolval:
		return Operand{Literal: Canonical(strconv.FormatBool(v.Boolval.Boolval))}, true
	case *pg.A_Const_Sval:
		return Operand{Literal: Canonical(v.Sval.Sval)}, true
	}
	return Operand{}, false // NULL: "= NULL" never matches a row
}

// Canonical makes the spellings of booleans comparable.
func Canonical(value string) string {
	switch value {
	case "true":
		return "t"
	case "false":
		return "f"
	}
	return value
}

// columnName returns the column if node is a plain column reference.
func columnName(node *pg.Node) string {
	fields := node.GetColumnRef().GetFields()
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1].GetString_().GetSval()
}

func columnsInAll(nodes []*pg.Node) []string {
	var columns []string
	for _, n := range nodes {
		columns = append(columns, columnsIn(n)...)
	}
	return columns
}

// columnsIn lists every column mentioned anywhere below m.
func columnsIn(m proto.Message) []string {
	var columns []string
	walk(m.ProtoReflect(), func(m proto.Message) {
		ref, ok := m.(*pg.ColumnRef)
		if !ok || len(ref.Fields) == 0 {
			return
		}
		last := ref.Fields[len(ref.Fields)-1]
		if last.GetAStar() != nil {
			columns = append(columns, Star)
		} else {
			columns = append(columns, last.GetString_().GetSval())
		}
	})
	return columns
}

func hasSubquery(m proto.Message) bool {
	found := false
	walk(m.ProtoReflect(), func(m proto.Message) {
		if _, ok := m.(*pg.SubLink); ok {
			found = true
		}
	})
	return found
}

// walk visits m and every message below it.
func walk(m protoreflect.Message, visit func(proto.Message)) {
	if !m.IsValid() {
		return
	}
	visit(m.Interface())
	m.Range(func(field protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if field.Message() == nil {
			return true
		}
		if field.IsList() {
			for i := range v.List().Len() {
				walk(v.List().Get(i).Message(), visit)
			}
		} else {
			walk(v.Message(), visit)
		}
		return true
	})
}

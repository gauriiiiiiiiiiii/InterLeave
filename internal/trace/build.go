package trace

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
)

// requestPause is how long a connection must be idle before untagged
// statements count as a new request.
const requestPause = 50 * time.Millisecond

// Access is one executed statement that reads or writes rows, with the values
// it ran with. Its embedded Statement holds the SQL as written.
type Access struct {
	sqlparse.Statement `json:"statement"`

	Txn       string              `json:"txn"` // connection and transaction number
	Isolation string              `json:"isolation,omitempty"`
	Keys      map[string]string   `json:"keys,omitempty"`     // resolved col = value conditions
	Inserted  []map[string]string `json:"inserted,omitempty"` // resolved values per inserted row
	// Row holds the known column values of the row a SELECT returned, if it
	// returned exactly one: its keys and its result.
	Row      map[string]string `json:"row,omitempty"`
	Rows     int64             `json:"rows"`
	NotFound bool              `json:"not_found,omitempty"` // a SELECT that found nothing
	Error    string            `json:"error,omitempty"`
	Start    time.Time         `json:"start"`
}

// Trace is everything one API request did in the database, in order.
type Trace struct {
	Endpoint string   `json:"endpoint"`
	Request  string   `json:"request"`
	Tagged   bool     `json:"tagged"` // false if requests were guessed from timing
	Accesses []Access `json:"accesses"`
}

// Coverage says how much of the traffic the analysis is based on.
type Coverage struct {
	Statements    int            `json:"statements"` // those that read or write rows
	Understood    int            `json:"understood"`
	NotUnderstood map[string]int `json:"not_understood,omitempty"` // count by reason
	Gaps          int            `json:"gaps"`                     // times the decoder lost messages
}

// Percent returns the share of understood statements.
func (c Coverage) Percent() float64 {
	if c.Statements == 0 {
		return 0
	}
	return 100 * float64(c.Understood) / float64(c.Statements)
}

type Result struct {
	Traces   []Trace
	Coverage Coverage
}

// requestKey identifies a request while traces are being built.
type requestKey struct {
	tag  sqlparse.Tag
	conn uint64 // for untagged requests
	n    int
}

type builder struct {
	requests map[requestKey]*Trace
	coverage Coverage
	parsed   map[string]sqlparse.Statement
}

// Build groups records into requests. Statements with a tag belong to the
// request it names, and so do untagged ones in the same transaction. The rest
// is grouped by connection and time.
func Build(records []Record) Result {
	b := builder{
		requests: map[requestKey]*Trace{},
		coverage: Coverage{NotUnderstood: map[string]int{}},
		parsed:   map[string]sqlparse.Statement{},
	}
	byConn := map[uint64][]Record{}
	for _, r := range records {
		if r.Kind == protocol.KindGap {
			b.coverage.Gaps++
		}
		byConn[r.Conn] = append(byConn[r.Conn], r)
	}
	for _, conn := range slices.Sorted(maps.Keys(byConn)) {
		b.addConnection(conn, byConn[conn])
	}

	var traces []Trace
	for _, t := range b.requests {
		slices.SortStableFunc(t.Accesses, func(a, b Access) int { return a.Start.Compare(b.Start) })
		if !t.Tagged {
			t.Endpoint = untaggedName(t.Accesses)
		}
		traces = append(traces, *t)
	}
	slices.SortFunc(traces, func(a, b Trace) int {
		return cmp.Or(a.Accesses[0].Start.Compare(b.Accesses[0].Start), cmp.Compare(a.Request, b.Request))
	})
	return Result{Traces: traces, Coverage: b.coverage}
}

func (b *builder) addConnection(conn uint64, records []Record) {
	session := "" // isolation level set for the whole session
	untagged := 0
	var lastEnd time.Time
	for txn := range transactions(records) {
		statements := make([]sqlparse.Statement, len(txn))
		isolation := session
		var owner sqlparse.Tag
		for i, r := range txn {
			statements[i] = b.parse(r.Event)
			switch s := statements[i]; s.Kind {
			case sqlparse.Begin, sqlparse.SetTxn:
				isolation = cmp.Or(s.Isolation, isolation)
			case sqlparse.SetSession:
				session = s.Isolation
			}
			if owner == (sqlparse.Tag{}) {
				owner = tagOf(r.Event)
			}
		}
		if len(txn) == 0 {
			continue
		}
		if txn[0].Start.Sub(lastEnd) > requestPause {
			untagged++
		}
		last := txn[len(txn)-1]
		lastEnd = last.Start.Add(last.Duration)

		for i, r := range txn {
			if !statements[i].IsData() {
				continue
			}
			b.count(statements[i])
			key := requestKey{tag: cmp.Or(tagOf(r.Event), owner)}
			if key.tag == (sqlparse.Tag{}) {
				key.conn, key.n = conn, untagged
			}
			t := b.request(key)
			t.Accesses = append(t.Accesses, newAccess(statements[i], r, isolation))
		}
	}
}

// transactions yields the statements of each transaction in order.
func transactions(records []Record) func(yield func([]Record) bool) {
	return func(yield func([]Record) bool) {
		var current []Record
		for _, r := range records {
			if r.Kind != protocol.KindStatement {
				continue
			}
			if len(current) > 0 && current[0].Txn != r.Txn {
				if !yield(current) {
					return
				}
				current = nil
			}
			current = append(current, r)
		}
		yield(current)
	}
}

func tagOf(e protocol.Event) sqlparse.Tag {
	if e.Reused {
		return sqlparse.Tag{}
	}
	tag, _ := sqlparse.ParseTag(e.SQL)
	return tag
}

func (b *builder) request(key requestKey) *Trace {
	t := b.requests[key]
	if t == nil {
		t = &Trace{Endpoint: key.tag.Route, Request: key.tag.Request, Tagged: true}
		if key.tag == (sqlparse.Tag{}) {
			t.Request, t.Tagged = fmt.Sprintf("conn%d#%d", key.conn, key.n), false
		}
		b.requests[key] = t
	}
	return t
}

// parse caches by text, since the same few statements run over and over.
func (b *builder) parse(e protocol.Event) sqlparse.Statement {
	_, sql := sqlparse.ParseTag(e.SQL)
	key := fmt.Sprint(e.Part, sql)
	s, ok := b.parsed[key]
	if !ok {
		s = sqlparse.Parse(sql, e.Part)
		b.parsed[key] = s
	}
	return s
}

func (b *builder) count(s sqlparse.Statement) {
	b.coverage.Statements++
	if s.Kind == sqlparse.Unknown {
		b.coverage.NotUnderstood[s.Reason]++
	} else {
		b.coverage.Understood++
	}
}

func newAccess(s sqlparse.Statement, r Record, isolation string) Access {
	a := Access{
		Statement: s, Txn: fmt.Sprintf("%d-%d", r.Conn, r.Txn), Isolation: isolation,
		Keys: resolve(s.Keys, r.Params), Rows: r.Rows, Error: r.ErrorCode, Start: r.Start,
	}
	for _, row := range s.Inserted {
		a.Inserted = append(a.Inserted, resolve(row, r.Params))
	}
	if len(a.Inserted) == 1 && r.Rows == 1 {
		a.addOutputs(a.Inserted[0], r.Row) // e.g. the new ID, from RETURNING
	}
	if s.Kind == sqlparse.Select && r.ErrorCode == "" && !r.Suspended {
		a.NotFound = r.Rows == 0 || s.ChecksExistence && isZero(r.Row)
		if r.Rows == 1 && !s.ChecksExistence {
			a.Row = maps.Clone(a.Keys)
			a.addOutputs(a.Row, r.Row)
		}
	}
	return a
}

// addOutputs stores the columns of a result row under their table names.
func (a *Access) addOutputs(values, result map[string]string) {
	for name, value := range result {
		if column := outputColumn(a.Statement, name); column != "" {
			values[column] = sqlparse.Canonical(value)
		}
	}
}

// outputColumn maps a result column back to the table's column. Results of
// expressions have none.
func outputColumn(s sqlparse.Statement, name string) string {
	if column, ok := s.Outputs[name]; ok {
		return column
	}
	if slices.Contains(s.Read, sqlparse.Star) {
		return name
	}
	return ""
}

func isZero(row map[string]string) bool {
	for _, v := range row {
		return v == "0" || v == "f"
	}
	return false
}

// resolve replaces parameters by their values and leaves out unknown ones.
func resolve(operands map[string]sqlparse.Operand, params []protocol.Value) map[string]string {
	values := map[string]string{}
	for column, o := range operands {
		if o.Param == 0 {
			values[column] = o.Literal
		} else if o.Param <= len(params) {
			if p := params[o.Param-1]; !p.Null && !p.Unknown {
				values[column] = sqlparse.Canonical(p.Text)
			}
		}
	}
	return values
}

// untaggedName names an endpoint after what it does, so that requests doing
// the same thing are counted together.
func untaggedName(accesses []Access) string {
	var steps []string
	for _, a := range accesses {
		step := strings.TrimSpace(string(a.Kind) + " " + a.Table)
		if !slices.Contains(steps, step) {
			steps = append(steps, step)
		}
	}
	const most = 4
	if len(steps) > most {
		steps = append(steps[:most], "...")
	}
	return "(untagged) " + strings.Join(steps, ", ")
}

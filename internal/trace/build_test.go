package trace

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
)

// script builds records for one connection. Each statement takes 1ms.
type script struct {
	conn    uint64
	txn     int64
	now     time.Time
	records []Record
}

func newScript(conn uint64) *script {
	return &script{conn: conn, txn: 1, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (s *script) add(e protocol.Event) {
	s.now = s.now.Add(time.Millisecond)
	e.Txn, e.Start = s.txn, s.now
	s.records = append(s.records, Record{Conn: s.conn, Event: e})
}

func (s *script) run(sql string, params ...string) {
	e := protocol.Event{Kind: protocol.KindStatement, SQL: sql, Rows: 1}
	for _, p := range params {
		e.Params = append(e.Params, protocol.Value{Text: p})
	}
	s.add(e)
}

func (s *script) auto(sql string) { s.run(sql); s.txn++ }

func (s *script) begin(sql string) { s.run(sql); s.add(protocol.Event{Kind: protocol.KindTxnBegin}) }

func (s *script) end(sql string) {
	s.run(sql)
	s.add(protocol.Event{Kind: protocol.KindTxnEnd, Outcome: strings.ToLower(sql)})
	s.txn++
}

func summarize(traces []Trace) []string {
	var out []string
	for _, t := range traces {
		line := fmt.Sprintf("%s %s tagged=%v:", t.Endpoint, t.Request, t.Tagged)
		for _, a := range t.Accesses {
			line += fmt.Sprintf(" [%s %s %s", a.Txn, a.Kind, a.Table)
			if a.Isolation != "" {
				line += " " + a.Isolation
			}
			line += "]"
		}
		out = append(out, line)
	}
	return out
}

func TestBuild(t *testing.T) {
	const tagA, tagB = ` /*route='/a',req='1'*/`, ` /*route='/b',req='2'*/`
	tests := []struct {
		name  string
		build func(s *script)
		want  []string
	}{
		{"untagged statements belong to the request of their transaction", func(s *script) {
			s.begin("BEGIN")
			s.run("SELECT v FROM t" + tagA)
			s.run("UPDATE t SET v = 1")
			s.end("COMMIT")
		}, []string{"/a 1 tagged=true: [1-1 select t] [1-1 update t]"}},

		{"one request can have several transactions", func(s *script) {
			s.auto("SELECT v FROM t" + tagA)
			s.auto("UPDATE t SET v = 1" + tagA)
			s.auto("SELECT v FROM t" + tagB)
		}, []string{"/a 1 tagged=true: [1-1 select t] [1-2 update t]", "/b 2 tagged=true: [1-3 select t]"}},

		{"isolation level of one transaction", func(s *script) {
			s.begin("BEGIN ISOLATION LEVEL SERIALIZABLE")
			s.run("SELECT v FROM t" + tagA)
			s.end("COMMIT")
			s.begin("BEGIN")
			s.run("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ")
			s.run("SELECT v FROM t" + tagA)
			s.end("COMMIT")
			s.auto("SELECT v FROM t" + tagA)
		}, []string{"/a 1 tagged=true: [1-1 select t serializable] [1-2 select t repeatable read] [1-3 select t]"}},

		{"isolation level of the session", func(s *script) {
			s.auto("SET default_transaction_isolation = 'serializable'")
			s.auto("SELECT v FROM t" + tagA)
			s.begin("BEGIN ISOLATION LEVEL READ COMMITTED")
			s.run("SELECT v FROM t" + tagA)
			s.end("COMMIT")
		}, []string{"/a 1 tagged=true: [1-2 select t serializable] [1-3 select t read committed]"}},

		{"without tags a pause starts a new request", func(s *script) {
			s.auto("SELECT v FROM t")
			s.auto("UPDATE t SET v = 1")
			s.now = s.now.Add(time.Second)
			s.auto("SELECT v FROM t")
		}, []string{"(untagged) select t, update t conn1#1 tagged=false: [1-1 select t] [1-2 update t]",
			"(untagged) select t conn1#2 tagged=false: [1-3 select t]"}},

		{"a pause inside a transaction does not split it", func(s *script) {
			s.begin("BEGIN")
			s.run("SELECT v FROM t")
			s.now = s.now.Add(time.Second)
			s.run("UPDATE t SET v = 1")
			s.end("COMMIT")
		}, []string{"(untagged) select t, update t conn1#1 tagged=false: [1-1 select t] [1-1 update t]"}},

		{"the tag of a reused prepared statement is ignored", func(s *script) {
			s.add(protocol.Event{Kind: protocol.KindStatement, SQL: "SELECT v FROM t" + tagA, Reused: true})
		}, []string{"(untagged) select t conn1#1 tagged=false: [1-1 select t]"}},

		{"statements that touch no rows are left out", func(s *script) {
			s.auto("SET search_path = x")
			s.auto("SELECT 1")
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScript(1)
			tt.build(s)
			if got := summarize(Build(s.records).Traces); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(tt.want, "\n  "))
			}
		})
	}
}

func TestBuildMergesConnectionsOfOneRequest(t *testing.T) {
	const tag = ` /*route='/a',req='1'*/`
	one, two := newScript(1), newScript(2)
	two.now = two.now.Add(500 * time.Microsecond)
	one.auto("SELECT v FROM t" + tag)
	two.auto("UPDATE t SET v = 1" + tag)
	one.auto("DELETE FROM t" + tag)
	got := summarize(Build(append(two.records, one.records...)).Traces)
	want := []string{"/a 1 tagged=true: [1-1 select t] [2-1 update t] [1-2 delete t]"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildResolvesValues(t *testing.T) {
	s := newScript(1)
	s.add(protocol.Event{Kind: protocol.KindStatement, SQL: "SELECT id AS x, v FROM t WHERE a = $1 AND b = $2 AND c = $3 AND d = 4",
		Params: []protocol.Value{{Text: "true"}, {Unknown: true}, {Null: true}}, Rows: 1, Row: map[string]string{"x": "9", "v": "1"}})
	s.run("INSERT INTO t (a, b) VALUES ($1, 2)", "1")
	a := Build(s.records).Traces[0].Accesses
	if want := map[string]string{"a": "t", "d": "4"}; !reflect.DeepEqual(a[0].Keys, want) {
		t.Errorf("Keys = %v, want %v", a[0].Keys, want)
	}
	if want := map[string]string{"a": "t", "d": "4", "id": "9", "v": "1"}; !reflect.DeepEqual(a[0].Row, want) {
		t.Errorf("Row = %v, want %v", a[0].Row, want)
	}
	if want := []map[string]string{{"a": "1", "b": "2"}}; !reflect.DeepEqual(a[1].Inserted, want) {
		t.Errorf("Inserted = %v, want %v", a[1].Inserted, want)
	}
}

func TestNotFound(t *testing.T) {
	tests := []struct {
		sql  string
		rows int64
		row  map[string]string
		want bool
	}{
		{"SELECT id FROM t WHERE id = 1", 0, nil, true},
		{"SELECT id FROM t WHERE id = 1", 1, map[string]string{"id": "0"}, false},
		{"SELECT count(*) FROM t WHERE id = 1", 1, map[string]string{"count": "0"}, true},
		{"SELECT count(*) FROM t WHERE id = 1", 1, map[string]string{"count": "2"}, false},
		{"SELECT EXISTS(SELECT 1 FROM t WHERE id = 1)", 1, map[string]string{"exists": "f"}, true},
		{"SELECT EXISTS(SELECT 1 FROM t WHERE id = 1)", 1, map[string]string{"exists": "t"}, false},
		{"UPDATE t SET v = 1 WHERE id = 1", 0, nil, false},
	}
	for _, tt := range tests {
		s := newScript(1)
		s.add(protocol.Event{Kind: protocol.KindStatement, SQL: tt.sql, Rows: tt.rows, Row: tt.row})
		if got := Build(s.records).Traces[0].Accesses[0].NotFound; got != tt.want {
			t.Errorf("%s with %d rows %v: NotFound = %v", tt.sql, tt.rows, tt.row, got)
		}
	}
}

func TestBuildCountsCoverage(t *testing.T) {
	s := newScript(1)
	s.auto("SELECT v FROM t")
	s.auto("SELECT a.v FROM a JOIN b ON a.id = b.id")
	s.auto("SELECT a.w FROM a JOIN b ON a.id = b.id")
	s.auto("SET x = 1")
	s.records = append(s.records, Record{Conn: 1, Event: protocol.Event{Kind: protocol.KindGap}})
	got := Build(s.records).Coverage
	want := Coverage{Statements: 3, Understood: 1, Gaps: 1, NotUnderstood: map[string]int{"join": 2}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestWriterAndReader(t *testing.T) {
	var file bytes.Buffer
	w := NewWriter(&file)
	want := protocol.Event{Kind: protocol.KindStatement, SQL: "SELECT '<a>'", Rows: 3, Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	w.Write(7, want)
	// The proxy may have been killed in the middle of a line.
	file.WriteString(`{"conn":7,"kind":"stat`)
	got, err := Read(&file)
	if err != nil || len(got) != 1 || got[0].Conn != 7 || !reflect.DeepEqual(got[0].Event, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := Read(strings.NewReader("not json\n{}\n")); err == nil {
		t.Error("a damaged file was accepted")
	}
}

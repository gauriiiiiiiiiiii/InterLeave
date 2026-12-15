package protocol

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

type step func(*Tracker)

func encode(t *testing.T, m pgproto3.Message) Message {
	t.Helper()
	raw, err := m.Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	return Message{Type: raw[0], Body: raw[headerSize:]}
}

// describeEvent gives events a compact form so that scripts stay readable.
func describeEvent(e Event) string {
	switch e.Kind {
	case KindStatement:
		s := fmt.Sprintf("txn%d %q", e.Txn, e.SQL)
		if e.Part > 0 {
			s += fmt.Sprintf(" part%d", e.Part)
		}
		if e.ErrorCode != "" {
			return s + " error=" + e.ErrorCode
		}
		if e.Suspended {
			return s + " suspended"
		}
		return s + fmt.Sprintf(" %s rows=%d", e.Tag, e.Rows)
	case KindTxnBegin:
		return fmt.Sprintf("txn%d begin", e.Txn)
	case KindTxnEnd:
		return fmt.Sprintf("txn%d end %s", e.Txn, e.Outcome)
	default:
		return string(e.Kind)
	}
}

func TestTracker(t *testing.T) {
	client := func(ms ...pgproto3.FrontendMessage) step {
		return func(tr *Tracker) {
			for _, m := range ms {
				tr.Client(encode(t, m), time.Time{})
			}
		}
	}
	serverAt := func(quiet bool, ms ...pgproto3.BackendMessage) step {
		return func(tr *Tracker) {
			for _, m := range ms {
				tr.Server(encode(t, m), time.Time{}, quiet)
			}
		}
	}
	server := func(ms ...pgproto3.BackendMessage) step { return serverAt(true, ms...) }
	gap := step(func(tr *Tracker) { tr.Gap() })
	closeConn := step(func(tr *Tracker) { tr.Close() })

	query := func(sql string) pgproto3.FrontendMessage { return &pgproto3.Query{String: sql} }
	parse := func(name, sql string) pgproto3.FrontendMessage { return &pgproto3.Parse{Name: name, Query: sql} }
	bind := func(portal, stmt string) pgproto3.FrontendMessage {
		return &pgproto3.Bind{DestinationPortal: portal, PreparedStatement: stmt}
	}
	describe := &pgproto3.Describe{ObjectType: 'P'}
	execute := func(portal string) pgproto3.FrontendMessage { return &pgproto3.Execute{Portal: portal} }
	sync := &pgproto3.Sync{}

	done := func(tag string) pgproto3.BackendMessage { return &pgproto3.CommandComplete{CommandTag: []byte(tag)} }
	ready := func(status byte) pgproto3.BackendMessage { return &pgproto3.ReadyForQuery{TxStatus: status} }
	fail := func(code string) pgproto3.BackendMessage { return &pgproto3.ErrorResponse{Code: code, Message: "boom"} }
	parsed, bound, closed := &pgproto3.ParseComplete{}, &pgproto3.BindComplete{}, &pgproto3.CloseComplete{}
	noData, rowDesc := &pgproto3.NoData{}, &pgproto3.RowDescription{}

	tests := []struct {
		name  string
		steps []step
		want  []string
	}{
		{"simple query in autocommit", []step{
			client(query("select 1")), server(rowDesc, done("SELECT 1"), ready('I')),
		}, []string{`txn1 "select 1" SELECT 1 rows=1`}},

		{"each autocommit statement is its own transaction", []step{
			client(query("a")), server(done("UPDATE 2"), ready('I')),
			client(query("b")), server(done("INSERT 0 1"), ready('I')),
		}, []string{`txn1 "a" UPDATE 2 rows=2`, `txn2 "b" INSERT 0 1 rows=1`}},

		{"explicit transaction that commits", []step{
			client(query("begin")), server(done("BEGIN"), ready('T')),
			client(query("u")), server(done("UPDATE 1"), ready('T')),
			client(query("commit")), server(done("COMMIT"), ready('I')),
		}, []string{`txn1 "begin" BEGIN rows=0`, `txn1 begin`, `txn1 "u" UPDATE 1 rows=1`,
			`txn1 "commit" COMMIT rows=0`, `txn1 end commit`}},

		{"commit of a failed transaction is a rollback", []step{
			client(query("begin")), server(done("BEGIN"), ready('T')),
			client(query("bad")), server(fail("42601"), ready('E')),
			client(query("commit")), server(done("ROLLBACK"), ready('I')),
		}, []string{`txn1 "begin" BEGIN rows=0`, `txn1 begin`, `txn1 "bad" error=42601`,
			`txn1 "commit" ROLLBACK rows=0`, `txn1 end rollback`}},

		{"several statements in one simple query", []step{
			client(query("a; b; c")), server(done("UPDATE 1"), done("UPDATE 2"), fail("23505"), ready('I')),
		}, []string{`txn1 "a; b; c" UPDATE 1 rows=1`, `txn1 "a; b; c" part1 UPDATE 2 rows=2`,
			`txn1 "a; b; c" part2 error=23505`}},

		{"empty query produces nothing", []step{
			client(query("")), server(&pgproto3.EmptyQueryResponse{}, ready('I')),
			client(query("a")), server(done("UPDATE 1"), ready('I')),
		}, []string{`txn2 "a" UPDATE 1 rows=1`}},

		{"extended query with the unnamed statement", []step{
			client(parse("", "select $1"), bind("", ""), describe, execute(""), sync),
			server(parsed, bound, rowDesc, done("SELECT 1"), ready('I')),
		}, []string{`txn1 "select $1" SELECT 1 rows=1`}},

		{"named statement is prepared once and run twice", []step{
			client(parse("s1", "q1"), &pgproto3.Describe{ObjectType: 'S', Name: "s1"}, sync),
			server(parsed, &pgproto3.ParameterDescription{}, noData, ready('I')),
			client(bind("", "s1"), execute(""), sync), server(bound, done("UPDATE 1"), ready('I')),
			client(bind("", "s1"), execute(""), sync), server(bound, done("UPDATE 2"), ready('I')),
		}, []string{`txn2 "q1" UPDATE 1 rows=1`, `txn3 "q1" UPDATE 2 rows=2`}},

		{"closed statement is forgotten", []step{
			client(parse("s1", "q1"), &pgproto3.Close{ObjectType: 'S', Name: "s1"}, bind("", "s1"), execute(""), sync),
			server(parsed, closed, fail("26000"), ready('I')),
		}, []string{`txn1 "" error=26000`}},

		{"pipeline shares one implicit transaction", []step{
			client(parse("", "a"), bind("", ""), execute(""), parse("", "b"), bind("", ""), execute(""), sync),
			server(parsed, bound, done("UPDATE 1"), parsed, bound, done("UPDATE 2"), ready('I')),
		}, []string{`txn1 "a" UPDATE 1 rows=1`, `txn1 "b" UPDATE 2 rows=2`}},

		{"after an error the server skips to the next sync", []step{
			client(parse("", "a"), bind("", ""), execute(""), parse("", "b"), bind("", ""), execute(""), sync,
				parse("", "c"), bind("", ""), execute(""), sync),
			server(parsed, bound, fail("23505"), ready('I'), parsed, bound, done("UPDATE 3"), ready('I')),
		}, []string{`txn1 "a" error=23505`, `txn2 "c" UPDATE 3 rows=3`}},

		{"parse error names the statement", []step{
			client(parse("", "selec"), &pgproto3.Describe{ObjectType: 'S'}, sync), server(fail("42601"), ready('I')),
		}, []string{`txn1 "selec" error=42601`}},

		{"pipelined simple queries", []step{
			client(query("a"), query("b")),
			server(done("UPDATE 1"), ready('I'), done("UPDATE 2"), ready('I')),
		}, []string{`txn1 "a" UPDATE 1 rows=1`, `txn2 "b" UPDATE 2 rows=2`}},

		{"suspended portal resumes", []step{
			client(parse("", "a"), bind("p", ""), execute("p"), execute("p"), sync),
			server(parsed, bound, &pgproto3.PortalSuspended{}, done("SELECT 3"), ready('I')),
		}, []string{`txn1 "a" suspended`, `txn1 "a" SELECT 3 rows=3`}},

		{"copy in over the extended protocol ignores syncs sent during the copy", []step{
			client(parse("", "copy t from stdin"), bind("", ""), execute(""), sync),
			server(parsed, bound, &pgproto3.CopyInResponse{}),
			client(sync, &pgproto3.CopyDone{}, sync),
			server(done("COPY 5"), ready('I')),
			client(query("a")), server(done("UPDATE 1"), ready('I')),
		}, []string{`txn1 "copy t from stdin" COPY 5 rows=5`, `txn2 "a" UPDATE 1 rows=1`}},

		{"startup messages are not statements", []step{
			server(&pgproto3.AuthenticationOk{}, &pgproto3.ParameterStatus{Name: "a", Value: "b"}),
			client(query("a")), server(done("UPDATE 1"), ready('I')),
		}, []string{`txn1 "a" UPDATE 1 rows=1`}},

		{"disconnect inside a transaction", []step{
			client(query("begin")), server(done("BEGIN"), ready('T')), closeConn,
		}, []string{`txn1 "begin" BEGIN rows=0`, `txn1 begin`, `txn1 end disconnect`}},

		{"after a gap nothing is reported until the connection is quiet", []step{
			client(query("a")), gap, server(done("UPDATE 1")),
			client(query("b")), serverAt(false, ready('I')), server(done("UPDATE 2"), ready('I')),
			client(query("c")), server(done("UPDATE 3"), ready('I')),
		}, []string{`gap`, `txn3 "c" UPDATE 3 rows=3`}},

		{"gap forgets the unnamed statement but keeps named ones", []step{
			client(parse("s1", "named"), parse("", "stale"), sync), server(parsed, parsed, ready('I')),
			gap, server(ready('I')),
			client(bind("", ""), execute(""), bind("", "s1"), execute(""), sync),
			server(bound, done("UPDATE 1"), bound, done("UPDATE 2"), ready('I')),
		}, []string{`gap`, `txn3 "" UPDATE 1 rows=1`, `txn3 "named" UPDATE 2 rows=2`}},

		{"transaction that ends during a gap has an unknown outcome", []step{
			client(query("begin")), server(done("BEGIN"), ready('T')),
			gap, server(ready('I')),
		}, []string{`txn1 "begin" BEGIN rows=0`, `txn1 begin`, `gap`, `txn1 end unknown`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			tr := NewTracker(func(e Event) { got = append(got, describeEvent(e)) })
			server(ready('I'))(tr) // every connection starts with one
			for _, s := range tt.steps {
				s(tr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(tt.want, "\n  "))
			}
		})
	}
}

func TestTrackerReportsPIDAndTiming(t *testing.T) {
	var got Event
	tr := NewTracker(func(e Event) { got = e })
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tr.Server(Message{Type: 'K', Body: []byte{0, 0, 1, 0, 9, 9, 9, 9}}, start, true)
	tr.Client(encode(t, &pgproto3.Query{String: "a"}), start)
	tr.Server(encode(t, &pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")}), start.Add(time.Second), true)
	if got.BackendPID != 256 || !got.Start.Equal(start) || got.Duration != time.Second {
		t.Errorf("pid=%d start=%v duration=%v", got.BackendPID, got.Start, got.Duration)
	}
}

// Statements over the framer's cap must still be reported, not lost.
func TestTrackerTruncatedSQL(t *testing.T) {
	for _, m := range []Message{
		{Type: 'Q', Body: []byte("insert into"), Truncated: true},
		{Type: 'P', Body: []byte("s1\x00insert into"), Truncated: true},
	} {
		var got []Event
		tr := NewTracker(func(e Event) { got = append(got, e) })
		tr.Client(m, time.Time{})
		tr.Server(encode(t, &pgproto3.ErrorResponse{Code: "1"}), time.Time{}, true)
		if len(got) != 1 || got[0].SQL != "insert into" {
			t.Errorf("type %c: got %+v", m.Type, got)
		}
	}
}

// Any garbage may reach the tracker; it must never panic.
func FuzzTracker(f *testing.F) {
	f.Add([]byte("Q\x05hello"), []byte("CEZ"))
	f.Fuzz(func(t *testing.T, client, server []byte) {
		tr := NewTracker(func(Event) {})
		for i := 0; i < max(len(client), len(server)); i++ {
			if i < len(client) {
				tr.Client(Message{Type: client[i], Body: client[i+1:], Truncated: i%2 == 0}, time.Time{})
			}
			if i < len(server) {
				tr.Server(Message{Type: server[i], Body: server[i+1:]}, time.Time{}, i%3 == 0)
			}
		}
		tr.Close()
	})
}

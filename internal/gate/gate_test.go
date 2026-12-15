package gate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
)

const read = "SELECT v FROM t WHERE id = 1"

// session plays one application connection. Each call to run is a round trip.
type session struct {
	t    *testing.T
	conn *Conn
	done chan struct{}
}

func (g *Gate) session(t *testing.T, pid byte) *session {
	s := &session{t: t, done: make(chan struct{})}
	s.conn = g.NewConn(s.done)
	s.conn.Server(protocol.Message{Type: 'K', Body: []byte{0, 0, 0, pid, 0, 0, 0, 0}})
	s.ready('I')
	return s
}

func (s *session) ready(status byte) {
	s.conn.Server(protocol.Message{Type: 'Z', Body: []byte{status}})
}

func (s *session) send(ms ...pgproto3.FrontendMessage) {
	for _, m := range ms {
		raw, err := m.Encode(nil)
		if err != nil {
			s.t.Error(err)
		}
		s.conn.Client(protocol.Message{Type: raw[0], Body: raw[5:]})
	}
}

func (s *session) run(sql string, status byte) {
	s.send(&pgproto3.Query{String: sql})
	s.ready(status)
}

// start runs f in the background and returns a channel that closes when it is done.
func start(f func()) chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	return done
}

func by(request, sql string) string { return fmt.Sprintf("%s /*req='%s'*/", sql, request) }

func arm(t *testing.T, g *Gate, occurrence int, timeout time.Duration) {
	t.Helper()
	err := g.Arm("A", Breakpoint{Fingerprint: sqlparse.Parse(read, 0).Fingerprint, Occurrence: occurrence, TimeoutMS: timeout.Milliseconds()})
	if err != nil {
		t.Fatal(err)
	}
}

func waitState(t *testing.T, g *Gate, want State) Status {
	t.Helper()
	var got Status
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if got, _ = g.Status("A"); got.State == want {
			return got
		}
	}
	t.Fatalf("state = %+v, want %s", got, want)
	return got
}

func mustFinish(t *testing.T, what string, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is stuck", what)
	}
}

func TestHoldsTheNextStatementUntilReleased(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	a.run("BEGIN", 'T')
	a.run(by("A", read), 'T')
	write := start(func() { a.run(by("A", "UPDATE t SET v = 2"), 'T') })

	if got := waitState(t, g, Held); len(got.PIDs) != 1 || got.PIDs[0] != 7 {
		t.Errorf("PIDs = %v, want [7]", got.PIDs)
	}
	b := g.session(t, 8)
	mustFinish(t, "another request", start(func() { b.run(by("B", read), 'I'); b.run(by("B", "UPDATE t SET v = 2"), 'I') }))
	select {
	case <-write:
		t.Fatal("the write was not held")
	case <-time.After(20 * time.Millisecond):
	}
	g.Disarm("A")
	mustFinish(t, "the held write", write)
	if _, ok := g.Status("A"); ok {
		t.Error("the breakpoint still exists")
	}
}

// Without this, a lock of an autocommit read would still be held while B runs,
// and a scope bug would look safe.
func TestTransactionControlPasses(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	mustFinish(t, "transaction control", start(func() {
		a.run("BEGIN", 'T')
		a.run(by("A", read), 'T')
		a.run("COMMIT", 'I')
		a.run(by("A", "BEGIN"), 'T')
	}))
	write := start(func() { a.run(by("A", "UPDATE t SET v = 2"), 'T') })
	waitState(t, g, Held)
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

func TestUntaggedStatementInTheSameTransactionIsHeld(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	a.run("BEGIN", 'T')
	a.run(by("A", read), 'T')
	write := start(func() { a.run("UPDATE t SET v = 2", 'T') })
	waitState(t, g, Held)
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

func TestUntaggedStatementAfterTheTransactionPasses(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	a.run(by("A", read), 'I')
	// The connection went back to the pool; this may be anyone's statement.
	mustFinish(t, "an untagged statement", start(func() { a.run("UPDATE t SET v = 2", 'I') }))
}

func TestHoldsOnAnotherConnectionOfTheRequest(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	g.session(t, 7).run(by("A", read), 'I')
	other := g.session(t, 8)
	write := start(func() { other.run(by("A", "UPDATE t SET v = 2"), 'I') })
	if got := waitState(t, g, Held); len(got.PIDs) != 2 {
		t.Errorf("PIDs = %v, want both connections", got.PIDs)
	}
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

func TestSecondOccurrence(t *testing.T) {
	g := New()
	arm(t, g, 2, time.Minute)
	a := g.session(t, 7)
	mustFinish(t, "the first read", start(func() { a.run(by("A", read), 'I'); a.run(by("A", read), 'I') }))
	write := start(func() { a.run(by("A", "UPDATE t SET v = 2"), 'I') })
	waitState(t, g, Held)
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

// A driver that caches statements first only prepares the read.
func TestPreparingIsNotReading(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	mustFinish(t, "the read", start(func() {
		a.send(&pgproto3.Parse{Name: "s", Query: by("A", read)}, &pgproto3.Describe{ObjectType: 'S', Name: "s"}, &pgproto3.Sync{})
		a.ready('I')
		a.send(&pgproto3.Bind{PreparedStatement: "s"}, &pgproto3.Execute{}, &pgproto3.Sync{})
		a.ready('I')
	}))
	write := start(func() { a.send(&pgproto3.Parse{Name: "w", Query: by("A", "UPDATE t SET v = 2")}) })
	waitState(t, g, Held)
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

func TestPipelinedWriteCannotBeHeld(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	mustFinish(t, "the pipeline", start(func() {
		a.send(&pgproto3.Parse{Query: by("A", read)}, &pgproto3.Bind{}, &pgproto3.Execute{},
			&pgproto3.Parse{Query: by("A", "UPDATE t SET v = 2")}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{})
	}))
	if got := waitState(t, g, Failed); got.Reason == "" {
		t.Error("no reason given")
	}
}

func TestSeveralStatementsInOneMessageCannotBeHeld(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	g.session(t, 7).run(read+"; "+by("A", "UPDATE t SET v = 2"), 'I')
	waitState(t, g, Failed)
}

// The read must have finished before the other request starts.
func TestNotHeldBeforeTheReadIsAnswered(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	a.send(&pgproto3.Query{String: by("A", read)})
	write := start(func() { a.send(&pgproto3.Query{String: by("A", "UPDATE t SET v = 2")}) })
	time.Sleep(20 * time.Millisecond)
	if got, _ := g.Status("A"); got.State == Held {
		t.Fatal("held although the read is still running")
	}
	a.ready('I')
	waitState(t, g, Held)
	g.Disarm("A")
	mustFinish(t, "the write", write)
}

func TestTimeoutReleases(t *testing.T) {
	g := New()
	arm(t, g, 1, 30*time.Millisecond)
	a := g.session(t, 7)
	a.run(by("A", read), 'I')
	mustFinish(t, "the write", start(func() { a.run(by("A", "UPDATE t SET v = 2"), 'I') }))
	waitState(t, g, Expired)
}

func TestClosedConnectionIsNotHeld(t *testing.T) {
	g := New()
	arm(t, g, 1, time.Minute)
	a := g.session(t, 7)
	a.run(by("A", read), 'I')
	write := start(func() { a.run(by("A", "UPDATE t SET v = 2"), 'I') })
	waitState(t, g, Held)
	close(a.done)
	mustFinish(t, "the write", write)
}

func TestControlAPI(t *testing.T) {
	g := New()
	api := httptest.NewServer(g.Handler())
	defer api.Close()
	call := func(method, path, body string) (int, Status) {
		t.Helper()
		req, _ := http.NewRequest(method, api.URL+path, bytes.NewBufferString(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var s Status
		json.NewDecoder(resp.Body).Decode(&s)
		return resp.StatusCode, s
	}
	const path, valid = "/breakpoints/A", `{"fingerprint":"f","occurrence":1,"timeout_ms":1000}`
	if code, _ := call("GET", path, ""); code != http.StatusNotFound {
		t.Errorf("GET before PUT: %d", code)
	}
	for _, invalid := range []string{`{`, `{}`, `{"fingerprint":"f","occurrence":1,"timeout_ms":0}`, `{"fingerprint":"f","occurrence":1,"timeout_ms":999999999}`} {
		if code, _ := call("PUT", path, invalid); code != http.StatusBadRequest {
			t.Errorf("PUT %s: %d, want 400", invalid, code)
		}
	}
	if code, _ := call("PUT", path, valid); code != http.StatusNoContent {
		t.Errorf("PUT: %d", code)
	}
	if code, _ := call("PUT", path, valid); code != http.StatusBadRequest {
		t.Errorf("PUT twice: %d, want 400", code)
	}
	if code, s := call("GET", path, ""); code != http.StatusOK || s.State != Armed {
		t.Errorf("GET: %d %+v", code, s)
	}
	if code, _ := call("DELETE", path, ""); code != http.StatusNoContent {
		t.Errorf("DELETE: %d", code)
	}
	if code, _ := call("GET", path, ""); code != http.StatusNotFound {
		t.Errorf("GET after DELETE: %d", code)
	}
}

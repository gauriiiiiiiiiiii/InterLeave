package protocol

import (
	"bytes"
	"encoding/binary"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

type EventKind string

const (
	KindStatement EventKind = "statement"
	KindTxnBegin  EventKind = "txn_begin"
	KindTxnEnd    EventKind = "txn_end"
	KindGap       EventKind = "gap" // some traffic was not decoded
)

// Event is one thing that happened on a connection.
type Event struct {
	Kind       EventKind
	BackendPID uint32
	// Txn numbers the transactions of a connection from 1, including the
	// implicit one around each autocommit statement or pipeline.
	Txn int64

	// Set for statements.
	SQL          string // empty if unknown
	Part         int    // position within a multi-statement simple query
	Tag          string // e.g. "UPDATE 1"
	Rows         int64
	Suspended    bool // row limit reached, more rows may be fetched later
	ErrorCode    string
	ErrorMessage string
	Start        time.Time
	Duration     time.Duration

	// Set for txn_end: commit, rollback, disconnect or unknown.
	Outcome string
}

type opKind int

const (
	opParse opKind = iota
	opBind
	opDescribe
	opExecute
	opClose
	opSync
	opQuery
)

// op is a client message whose response has not arrived yet.
type op struct {
	kind  opKind
	sql   string
	part  int
	start time.Time
}

// Tracker matches server responses to client messages. Postgres answers
// strictly in order, so a FIFO queue is enough even for pipelined clients.
// It is not safe for concurrent use.
type Tracker struct {
	emit       func(Event)
	pid        uint32
	pending    []op
	statements map[string]string // prepared statement name -> SQL
	portals    map[string]string // portal name -> SQL
	copyingIn  bool
	lost       bool // a message was dropped; wait for a quiet point

	txn     int64
	status  byte // last ReadyForQuery status: I, T, E, or 0 before the first
	lastTag string
}

func NewTracker(emit func(Event)) *Tracker {
	return &Tracker{emit: emit, statements: map[string]string{}, portals: map[string]string{}}
}

// Client handles a message sent by the application.
func (t *Tracker) Client(m Message, at time.Time) {
	switch m.Type {
	case 'Q':
		t.push(opQuery, decodeQuery(m), at)
	case 'F': // function call: ends with ReadyForQuery like a simple query
		t.push(opQuery, "", at)
	case 'P':
		name, sql := decodeParse(m)
		t.statements[name] = sql
		t.push(opParse, sql, at)
	case 'B':
		// Only the two names are needed, and a Bind with large parameters
		// arrives truncated, so pgproto3 could not decode it.
		portal, rest := cutString(m.Body)
		statement, _ := cutString(rest)
		t.portals[portal] = t.statements[statement]
		t.push(opBind, t.portals[portal], at)
	case 'D':
		t.push(opDescribe, t.lookup(m.Body), at)
	case 'E':
		portal, _ := cutString(m.Body)
		t.push(opExecute, t.portals[portal], at)
	case 'C':
		t.closeObject(m.Body)
		t.push(opClose, "", at)
	case 'S':
		if !t.copyingIn { // the server ignores Sync during COPY FROM STDIN
			t.push(opSync, "", at)
		}
	case 'c', 'f': // CopyDone, CopyFail
		t.copyingIn = false
	}
}

// Server handles a message sent by Postgres. quiet means no request is waiting
// for its ReadyForQuery, which makes this a safe point to recover from a gap.
func (t *Tracker) Server(m Message, at time.Time, quiet bool) {
	if m.Type == 'K' && len(m.Body) >= 4 {
		t.pid = binary.BigEndian.Uint32(m.Body)
		return
	}
	if m.Type == 'Z' && len(m.Body) == 1 {
		t.ready(m.Body[0], quiet)
		return
	}
	if t.lost || len(t.pending) == 0 {
		return
	}
	head := t.pending[0]
	switch m.Type {
	case '1':
		t.popIf(opParse)
	case '2':
		t.popIf(opBind)
	case '3':
		t.popIf(opClose)
	case 'T', 'n':
		t.popIf(opDescribe)
	case 'G':
		t.beginCopyIn()
	case 'C':
		tag := string(bytes.TrimRight(m.Body, "\x00"))
		t.lastTag = tag
		t.complete(head, at, Event{Tag: tag, Rows: pgconn.NewCommandTag(tag).RowsAffected()})
	case 's':
		t.complete(head, at, Event{Suspended: true})
	case 'I':
		t.popIf(opExecute)
	case 'E':
		t.fail(head, m, at)
	}
}

// Gap records that at least one message was dropped. Matching responses to
// requests is impossible until the connection is quiet again.
func (t *Tracker) Gap() {
	if !t.lost {
		t.emitEvent(Event{Kind: KindGap})
	}
	t.lost = true
	t.pending = nil
	t.copyingIn = false
	t.lastTag = ""
	// The dropped message may have replaced these.
	delete(t.statements, "")
	clear(t.portals)
}

// Close reports a transaction that was still open when the connection ended.
func (t *Tracker) Close() {
	if t.inTransaction() {
		t.emitEvent(Event{Kind: KindTxnEnd, Outcome: "disconnect"})
	}
}

func (t *Tracker) ready(status byte, quiet bool) {
	if t.lost {
		t.pending = nil
		t.lost = !quiet
	} else {
		t.popThroughBoundary()
	}
	wasIn := t.inTransaction()
	t.status = status
	switch {
	case !wasIn && t.inTransaction():
		t.emitEvent(Event{Kind: KindTxnBegin})
	case wasIn && !t.inTransaction():
		t.emitEvent(Event{Kind: KindTxnEnd, Outcome: outcome(t.lastTag)})
	}
	if status == 'I' {
		t.txn++ // the ReadyForQuery that ends startup makes this 1
	}
}

func (t *Tracker) inTransaction() bool { return t.status == 'T' || t.status == 'E' }

func outcome(tag string) string {
	switch tag {
	case "COMMIT":
		return "commit"
	case "ROLLBACK":
		return "rollback"
	}
	return "unknown"
}

func (t *Tracker) push(kind opKind, sql string, at time.Time) {
	t.pending = append(t.pending, op{kind: kind, sql: sql, start: at})
}

func (t *Tracker) popIf(kind opKind) {
	if t.pending[0].kind == kind {
		t.pending = t.pending[1:]
	}
}

func (t *Tracker) popThroughBoundary() {
	for i, o := range t.pending {
		if o.kind == opSync || o.kind == opQuery {
			t.pending = t.pending[i+1:]
			return
		}
	}
	t.pending = nil
}

// complete emits a finished statement. A simple query stays at the head until
// ReadyForQuery because it may contain more statements.
func (t *Tracker) complete(head op, at time.Time, e Event) {
	if head.kind != opExecute && head.kind != opQuery {
		return
	}
	t.emitStatement(head, at, e)
	if head.kind == opExecute {
		t.pending = t.pending[1:]
		return
	}
	t.pending[0].part++
	t.pending[0].start = at
}

func (t *Tracker) fail(head op, m Message, at time.Time) {
	var resp pgproto3.ErrorResponse
	e := Event{ErrorCode: "unknown"}
	if resp.Decode(m.Body) == nil && resp.Code != "" {
		e.ErrorCode, e.ErrorMessage = resp.Code, resp.Message
	}
	t.emitStatement(head, at, e)
	if head.kind == opQuery {
		return
	}
	// The server discards everything up to the next Sync.
	for len(t.pending) > 0 && t.pending[0].kind != opSync {
		t.pending = t.pending[1:]
	}
}

func (t *Tracker) emitStatement(o op, at time.Time, e Event) {
	e.Kind, e.SQL, e.Part = KindStatement, o.sql, o.part
	e.Start, e.Duration = o.start, at.Sub(o.start)
	t.emitEvent(e)
}

func (t *Tracker) emitEvent(e Event) {
	e.BackendPID, e.Txn = t.pid, t.txn
	t.emit(e)
}

// beginCopyIn drops Syncs the client already sent: the server reads them as
// part of the copy stream and ignores them.
func (t *Tracker) beginCopyIn() {
	if t.pending[0].kind != opExecute {
		return
	}
	t.copyingIn = true
	kept := t.pending[:0]
	for _, o := range t.pending {
		if o.kind != opSync {
			kept = append(kept, o)
		}
	}
	t.pending = kept
}

// lookup resolves the target of a Describe or Close: 'S' + name or 'P' + name.
func (t *Tracker) lookup(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	name, _ := cutString(body[1:])
	if body[0] == 'S' {
		return t.statements[name]
	}
	return t.portals[name]
}

func (t *Tracker) closeObject(body []byte) {
	if len(body) == 0 {
		return
	}
	name, _ := cutString(body[1:])
	if body[0] == 'S' {
		delete(t.statements, name)
	} else {
		delete(t.portals, name)
	}
}

// decodeQuery and decodeParse restore the terminators that truncation cut off,
// so that the start of a very long statement is still reported.
func decodeQuery(m Message) string {
	body := m.Body
	if m.Truncated {
		body = append(body, 0)
	}
	var q pgproto3.Query
	if q.Decode(body) != nil {
		return ""
	}
	return q.String
}

func decodeParse(m Message) (name, sql string) {
	body := m.Body
	if m.Truncated {
		body = append(body, 0, 0, 0) // end of SQL, zero parameter types
	}
	var p pgproto3.Parse
	if p.Decode(body) != nil {
		return "", ""
	}
	return p.Name, p.Query
}

// cutString splits off a leading NUL-terminated string.
func cutString(b []byte) (string, []byte) {
	s, rest, _ := bytes.Cut(b, []byte{0})
	return string(s), rest
}

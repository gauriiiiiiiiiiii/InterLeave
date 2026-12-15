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
	Kind       EventKind `json:"kind"`
	BackendPID uint32    `json:"pid"`
	// Txn numbers the transactions of a connection from 1, including the
	// implicit one around each autocommit statement or pipeline.
	Txn int64 `json:"txn"`

	// Set for statements.
	SQL    string  `json:"sql,omitempty"`  // empty if unknown
	Part   int     `json:"part,omitempty"` // position within a multi-statement simple query
	Params []Value `json:"params,omitempty"`
	// Reused means the statement was prepared for an earlier execution, so a
	// request tag in its SQL may belong to another request.
	Reused bool   `json:"reused,omitempty"`
	Tag    string `json:"tag,omitempty"` // e.g. "UPDATE 1"
	Rows   int64  `json:"rows"`
	// Row holds the result if it was a single row. Long values and types we
	// can't decode are left out.
	Row          map[string]string `json:"row,omitempty"`
	Suspended    bool              `json:"suspended,omitempty"` // row limit reached, more rows may be fetched later
	ErrorCode    string            `json:"error,omitempty"`
	ErrorMessage string            `json:"error_message,omitempty"`
	Start        time.Time         `json:"start,omitzero"`
	Duration     time.Duration     `json:"duration_ns,omitempty"`

	// Set for txn_end: commit, rollback, disconnect or unknown.
	Outcome string `json:"outcome,omitempty"`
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

type column struct {
	name string
	typ  uint32
}

// prepared is a statement created by Parse.
type prepared struct {
	sql        string
	paramTypes []uint32
	columns    []column
	uses       int
}

// portal is a prepared statement bound to parameter values.
type portal struct {
	stmt          *prepared
	params        []Value
	resultFormats []int16
	reused        bool
}

// op is a client message whose response has not arrived yet.
type op struct {
	kind    opKind
	sql     string
	portal  portal    // for execute
	stmt    *prepared // for describe
	columns []column  // for query: the current result
	row     map[string]string
	part    int
	start   time.Time
}

// Tracker matches server responses to client messages. Postgres answers
// strictly in order, so a FIFO queue is enough even for pipelined clients.
// It is not safe for concurrent use.
type Tracker struct {
	emit       func(Event)
	pid        uint32
	pending    []op
	statements map[string]*prepared
	portals    map[string]portal
	copyingIn  bool
	lost       bool // a message was dropped; wait for a quiet point

	txn     int64
	status  byte // last ReadyForQuery status: I, T, E, or 0 before the first
	lastTag string
}

func NewTracker(emit func(Event)) *Tracker {
	return &Tracker{emit: emit, statements: map[string]*prepared{}, portals: map[string]portal{}}
}

// Client handles a message sent by the application.
func (t *Tracker) Client(m Message, at time.Time) {
	switch m.Type {
	case 'Q':
		t.push(op{kind: opQuery, sql: decodeQuery(m), start: at})
	case 'F': // function call: ends with ReadyForQuery like a simple query
		t.push(op{kind: opQuery, start: at})
	case 'P':
		name, stmt := decodeParse(m)
		t.statements[name] = stmt
		t.push(op{kind: opParse, sql: stmt.sql, start: at})
	case 'B':
		name, p := t.bind(m)
		t.portals[name] = p
		t.push(op{kind: opBind, sql: p.stmt.sql, start: at})
	case 'D':
		stmt := t.describeTarget(m.Body)
		t.push(op{kind: opDescribe, sql: stmt.sql, stmt: stmt, start: at})
	case 'E':
		name, _ := cutString(m.Body)
		p := t.portal(name)
		t.push(op{kind: opExecute, sql: p.stmt.sql, portal: p, start: at})
	case 'C':
		t.closeObject(m.Body)
		t.push(op{kind: opClose, start: at})
	case 'S':
		if !t.copyingIn { // the server ignores Sync during COPY FROM STDIN
			t.push(op{kind: opSync, start: at})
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
	case 't':
		if types := decodeParameterTypes(m); head.kind == opDescribe && types != nil {
			head.stmt.paramTypes = types
		}
	case 'n':
		t.popIf(opDescribe)
	case 'T':
		t.describeResult(m)
	case 'D':
		t.firstRow(m)
	case 'G':
		t.beginCopyIn()
	case 'C':
		tag := string(bytes.TrimRight(m.Body, "\x00"))
		t.lastTag = tag
		e := Event{Tag: tag, Rows: pgconn.NewCommandTag(tag).RowsAffected()}
		if e.Rows == 1 {
			e.Row = head.row
		}
		t.complete(head, at, e)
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

func (t *Tracker) push(o op) { t.pending = append(t.pending, o) }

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
	next := &t.pending[0]
	next.part++
	next.start, next.columns, next.row = at, nil, nil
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
	e.Params, e.Reused = o.portal.params, o.portal.reused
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

func (t *Tracker) portal(name string) portal {
	if p, ok := t.portals[name]; ok {
		return p
	}
	return portal{stmt: &prepared{}} // created by a message we missed
}

func (t *Tracker) statement(name string) *prepared {
	if s, ok := t.statements[name]; ok {
		return s
	}
	return &prepared{}
}

// describeTarget resolves a Describe body: 'S' + statement or 'P' + portal.
func (t *Tracker) describeTarget(body []byte) *prepared {
	if len(body) == 0 {
		return &prepared{}
	}
	name, _ := cutString(body[1:])
	if body[0] == 'S' {
		return t.statement(name)
	}
	return t.portal(name).stmt
}

// bind reads a Bind message. One with large parameters arrives truncated and
// can't be decoded, but its two leading names are always readable.
func (t *Tracker) bind(m Message) (name string, p portal) {
	name, rest := cutString(m.Body)
	statement, _ := cutString(rest)
	p.stmt = t.statement(statement)
	p.reused = p.stmt.uses > 0
	p.stmt.uses++

	var b pgproto3.Bind
	if m.Truncated || b.Decode(m.Body) != nil {
		return name, p
	}
	p.resultFormats = b.ResultFormatCodes
	for i, raw := range b.Parameters {
		p.params = append(p.params, decodeValue(typeAt(p.stmt.paramTypes, i), formatAt(b.ParameterFormatCodes, i), raw))
	}
	return name, p
}

// describeResult remembers the columns of a result, which arrive either for a
// Describe or at the start of each result of a simple query.
func (t *Tracker) describeResult(m Message) {
	columns := decodeColumns(m)
	switch head := &t.pending[0]; head.kind {
	case opDescribe:
		head.stmt.columns = columns
		t.pending = t.pending[1:]
	case opQuery:
		head.columns = columns
	}
}

func (t *Tracker) firstRow(m Message) {
	head := &t.pending[0]
	columns := head.columns
	if head.kind == opExecute {
		columns = head.portal.stmt.columns
	}
	if head.row == nil {
		head.row = decodeRow(m, columns, head.portal.resultFormats)
	}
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

func decodeParse(m Message) (name string, stmt *prepared) {
	body := m.Body
	if m.Truncated {
		body = append(body, 0, 0, 0) // end of SQL, zero parameter types
	}
	var p pgproto3.Parse
	if p.Decode(body) != nil {
		return "", &prepared{}
	}
	return p.Name, &prepared{sql: p.Query, paramTypes: p.ParameterOIDs}
}

// cutString splits off a leading NUL-terminated string.
func cutString(b []byte) (string, []byte) {
	s, rest, _ := bytes.Cut(b, []byte{0})
	return string(s), rest
}

package gate

import (
	"bytes"
	"encoding/binary"
	"sync"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
)

// Conn watches one connection. Client is called by the goroutine that forwards
// client messages, Server by the one that forwards server messages.
type Conn struct {
	gate *Gate
	done <-chan struct{} // closed when the connection ends

	// Used only by Client.
	statements map[string]statement // by prepared statement name
	portals    map[string]statement
	unsynced   *point // its read was sent, but the Sync was not
	reader     *point // its read ran on this connection

	mu          sync.Mutex
	pid         uint32
	outstanding int           // requests without a ReadyForQuery
	inTxn       bool          // as of the last ReadyForQuery
	answered    chan struct{} // closed and replaced at every ReadyForQuery
}

type statement struct {
	sql     string
	request string
}

// NewConn starts watching a connection whose startup message was just sent.
// Once done is closed, nothing is held any more.
func (g *Gate) NewConn(done <-chan struct{}) *Conn {
	return &Conn{
		gate: g, done: done, statements: map[string]statement{}, portals: map[string]statement{},
		outstanding: 1, answered: make(chan struct{}),
	}
}

// Server handles a message from Postgres. Only BackendKeyData and
// ReadyForQuery matter.
func (c *Conn) Server(m protocol.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case m.Type == 'K' && len(m.Body) >= 4:
		c.pid = binary.BigEndian.Uint32(m.Body)
	case m.Type == 'Z' && len(m.Body) == 1:
		c.outstanding--
		c.inTxn = m.Body[0] != 'I'
		close(c.answered)
		c.answered = make(chan struct{})
	}
}

// Client handles a message that is about to be forwarded to Postgres. It
// blocks for as long as the message must be held back.
func (c *Conn) Client(m protocol.Message) {
	switch m.Type {
	case 'Q':
		s := newStatement(cstring(&m.Body))
		c.holdBefore(s)
		c.execute(s, true)
		c.endCycle()
	case 'P':
		name := cstring(&m.Body)
		s := newStatement(cstring(&m.Body))
		c.statements[name] = s
		c.holdBefore(s)
	case 'B':
		portal := cstring(&m.Body)
		s := c.statements[cstring(&m.Body)]
		c.portals[portal] = s
		c.holdBefore(s)
	case 'E':
		c.execute(c.portals[cstring(&m.Body)], false)
	case 'S', 'F':
		c.endCycle()
	}
}

func newStatement(sql string) statement {
	tag, _ := sqlparse.ParseTag(sql)
	return statement{sql: sql, request: tag.Request}
}

// execute checks whether s is the read that a breakpoint waits for.
func (c *Conn) execute(s statement, simple bool) {
	p := c.gate.inState(s.request, Armed)
	if p == nil {
		return
	}
	if simple && sqlparse.Count(s.sql) > 1 {
		c.gate.finish(p, Failed, "the request sends several statements in one message, so it can't be paused between them")
		return
	}
	if sqlparse.Parse(s.sql, 0).Fingerprint == p.Fingerprint && c.gate.countRead(p) {
		c.unsynced = p
	}
}

// endCycle runs before a message that Postgres answers with ReadyForQuery.
func (c *Conn) endCycle() {
	c.mu.Lock()
	c.outstanding++
	pid := c.pid
	c.mu.Unlock()
	if c.unsynced != nil {
		c.gate.advance(c.unsynced, Armed, ReadDone, pid)
		c.reader, c.unsynced = c.unsynced, nil
	}
}

func (c *Conn) holdBefore(s statement) {
	if c.unsynced != nil && s.request != "" && c.gate.inState(s.request, Armed) == c.unsynced {
		c.gate.finish(c.unsynced, Failed, "the request sends the read and the next statement in one pipeline, so it can't be paused between them")
		c.unsynced = nil
		return
	}
	p := c.pointFor(s)
	if p == nil || isTransactionControl(s.sql) {
		return
	}
	c.hold(p)
}

// pointFor returns the breakpoint that s runs into. Statements without a tag
// belong to the request if its transaction is still open on this connection.
func (c *Conn) pointFor(s statement) *point {
	if s.request != "" {
		return c.gate.inState(s.request, ReadDone)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reader == nil || !c.inTxn {
		return nil
	}
	return c.reader
}

func isTransactionControl(sql string) bool {
	switch sqlparse.Parse(sql, 0).Kind {
	case sqlparse.Begin, sqlparse.End, sqlparse.Savepoint, sqlparse.SetTxn, sqlparse.SetSession:
		return true
	}
	return false
}

// hold waits until the gate opens. The breakpoint only counts as held once
// Postgres has answered everything before, so that the read has surely run.
func (c *Conn) hold(p *point) {
	for {
		c.mu.Lock()
		outstanding, answered, pid := c.outstanding, c.answered, c.pid
		c.mu.Unlock()
		if outstanding <= 0 {
			c.gate.advance(p, ReadDone, Held, pid)
			break
		}
		select {
		case <-answered:
		case <-p.open:
			return
		case <-c.done:
			return
		}
	}
	select {
	case <-p.open:
	case <-c.done:
	}
}

// cstring cuts a NUL-terminated string off the front of b.
func cstring(b *[]byte) string {
	s, rest, _ := bytes.Cut(*b, []byte{0})
	*b = rest
	return string(s)
}

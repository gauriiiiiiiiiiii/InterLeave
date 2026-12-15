package proxy

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
)

type direction int

const (
	clientToServer direction = iota
	serverToClient
)

// maxBody is how much of a message the decoder sees. Longer SQL is cut.
const maxBody = 64 << 10

// item is a message on its way to the decoder.
type item struct {
	dir   direction
	msg   protocol.Message
	at    time.Time
	gap   bool // messages were dropped just before this one
	quiet bool // no request is waiting for ReadyForQuery after this message
}

// tap copies one connection's traffic to a decoder goroutine. observe is called
// by the forwarding goroutines and never waits: when the decoder falls behind,
// whole messages are dropped and counted.
type tap struct {
	connID   uint64
	onEvent  func(uint64, protocol.Event)
	counters *counters
	items    chan item
	done     chan struct{}
	framers  [2]*protocol.Framer
	disabled atomic.Bool

	// mu keeps items in the order they were seen. It is only held for a
	// non-blocking channel send.
	mu          sync.Mutex
	gap         bool
	outstanding int // requests sent that still wait for ReadyForQuery
}

func newTap(connID uint64, buffer int, onEvent func(uint64, protocol.Event), c *counters) *tap {
	t := &tap{
		connID: connID, onEvent: onEvent, counters: c,
		items: make(chan item, buffer), done: make(chan struct{}),
		outstanding: 1, // the startup message is answered by ReadyForQuery too
	}
	t.framers[clientToServer] = protocol.NewFramer(maxBody, skipClient, func(m protocol.Message) { t.offer(clientToServer, m) })
	t.framers[serverToClient] = protocol.NewFramer(maxBody, skipServer(), func(m protocol.Message) { t.offer(serverToClient, m) })
	return t
}

// skipClient leaves out password messages, which must never be recorded, and
// COPY data, which is large and not needed.
func skipClient(typ byte) bool { return typ == 'p' || typ == 'd' }

// skipServer leaves out COPY data and all but the first row of each result.
func skipServer() func(typ byte) bool {
	inRows := false
	return func(typ byte) bool {
		again := inRows && typ == 'D'
		inRows = typ == 'D'
		return again || typ == 'd'
	}
}

// observe feeds forwarded bytes to the tap. Each direction has its own framer
// and must be fed by a single goroutine.
func (t *tap) observe(dir direction, p []byte) {
	if t.disabled.Load() {
		return
	}
	defer t.recoverFailure()
	t.framers[dir].Write(p)
	if t.framers[dir].Broken() {
		t.disable()
	}
}

func (t *tap) offer(dir direction, m protocol.Message) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countOutstanding(dir, m.Type)
	select {
	case t.items <- item{dir: dir, msg: m, at: time.Now(), gap: t.gap, quiet: t.outstanding <= 0}:
		t.gap = false
	default:
		t.gap = true
		t.counters.dropped.Add(1)
	}
}

// countOutstanding runs for dropped messages too, so that the decoder can tell
// when it is safe to start matching requests and responses again.
func (t *tap) countOutstanding(dir direction, typ byte) {
	switch {
	case dir == clientToServer && (typ == 'Q' || typ == 'S' || typ == 'F'):
		t.outstanding++
	case dir == serverToClient && typ == 'Z':
		t.outstanding--
	}
}

// decode runs in its own goroutine until close is called.
func (t *tap) decode() {
	defer close(t.done)
	tracker := protocol.NewTracker(func(e protocol.Event) { t.onEvent(t.connID, e) })
	for it := range t.items {
		if !t.disabled.Load() {
			t.handle(tracker, it)
		}
	}
	if !t.disabled.Load() {
		defer t.recoverFailure()
		tracker.Close()
	}
}

func (t *tap) handle(tracker *protocol.Tracker, it item) {
	defer t.recoverFailure()
	if it.gap {
		tracker.Gap()
	}
	if it.dir == clientToServer {
		tracker.Client(it.msg, it.at)
	} else {
		tracker.Server(it.msg, it.at, it.quiet)
	}
}

// recoverFailure turns a bug in our code into a lost trace instead of a lost
// connection.
func (t *tap) recoverFailure() {
	if recover() != nil {
		t.disable()
	}
}

func (t *tap) disable() {
	if !t.disabled.Swap(true) {
		t.counters.failures.Add(1)
	}
}

// close stops the decoder after it has worked through what is queued.
// observe must not be called any more.
func (t *tap) close() {
	close(t.items)
	<-t.done
}

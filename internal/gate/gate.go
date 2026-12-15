// Package gate pauses a request between two of its SQL statements. Confirm mode
// uses it to force the order of events that makes a race happen.
package gate

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"
)

// maxTimeout limits how long a transaction can be held, whatever the caller asks.
const maxTimeout = 2 * time.Minute

type State string

const (
	Armed    State = "armed"     // waiting for the read
	ReadDone State = "read_done" // the next statement of the request will be held
	Held     State = "held"
	Expired  State = "expired" // the timeout ended it
	Failed   State = "failed"  // the request can't be paused at this point
)

// Breakpoint says where to pause a request: before its first statement after
// the given read. BEGIN, COMMIT and the like don't count as statements here.
type Breakpoint struct {
	Fingerprint string `json:"fingerprint"` // of the read
	Occurrence  int    `json:"occurrence"`  // which execution of it, from 1
	TimeoutMS   int64  `json:"timeout_ms"`  // from now until everything is let go
}

type Status struct {
	State  State    `json:"state"`
	PIDs   []uint32 `json:"pids,omitempty"` // backends the request has used
	Reason string   `json:"reason,omitempty"`
}

// point is an armed breakpoint. Gate.mu guards all but open.
type point struct {
	Breakpoint
	state  State
	reason string
	seen   int
	pids   map[uint32]bool
	timer  *time.Timer
	open   chan struct{} // closed when nothing must be held any more
}

// Gate holds the breakpoints of all connections, one per request ID.
type Gate struct {
	mu     sync.Mutex
	points map[string]*point
}

func New() *Gate { return &Gate{points: map[string]*point{}} }

// Arm sets the breakpoint for a request that has not started yet.
func (g *Gate) Arm(request string, b Breakpoint) error {
	timeout := time.Duration(b.TimeoutMS) * time.Millisecond
	if b.Fingerprint == "" || b.Occurrence < 1 || timeout <= 0 || timeout > maxTimeout {
		return errors.New("need a fingerprint, an occurrence of at least 1 and a timeout of at most 2 minutes")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.points[request] != nil {
		return errors.New("this request already has a breakpoint")
	}
	p := &point{Breakpoint: b, state: Armed, pids: map[uint32]bool{}, open: make(chan struct{})}
	// The timer runs here and not in the confirmer, so that nothing stays
	// paused if the confirmer crashes.
	p.timer = time.AfterFunc(timeout, func() { g.finish(p, Expired, "timed out") })
	g.points[request] = p
	return nil
}

// Disarm removes a breakpoint and lets the request continue.
func (g *Gate) Disarm(request string) {
	g.mu.Lock()
	p := g.points[request]
	delete(g.points, request)
	g.mu.Unlock()
	if p != nil {
		p.timer.Stop()
		g.finish(p, Expired, "disarmed")
	}
}

func (g *Gate) Status(request string) (Status, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.points[request]
	if p == nil {
		return Status{}, false
	}
	return Status{State: p.state, PIDs: slices.Sorted(maps.Keys(p.pids)), Reason: p.reason}, true
}

// finish moves a breakpoint to a final state and opens the gate.
func (g *Gate) finish(p *point, s State, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-p.open:
	default:
		p.state, p.reason = s, reason
		close(p.open)
	}
}

// inState returns the request's breakpoint if it is in state s.
func (g *Gate) inState(request string, s State) *point {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p := g.points[request]; p != nil && p.state == s {
		return p
	}
	return nil
}

// advance moves p from one state to the next and records the backend.
func (g *Gate) advance(p *point, from, to State, pid uint32) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p.state != from {
		return false
	}
	p.state = to
	p.pids[pid] = true
	return true
}

// countRead returns true when the read ran as often as the breakpoint wants.
func (g *Gate) countRead(p *point) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	p.seen++
	return p.seen == p.Occurrence
}

// Handler serves the control API. It has no authentication and must only be
// reachable from the machine or network that runs the tests.
func (g *Gate) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /breakpoints/{request}", func(w http.ResponseWriter, r *http.Request) {
		var b Breakpoint
		err := json.NewDecoder(r.Body).Decode(&b)
		if err == nil {
			err = g.Arm(r.PathValue("request"), b)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /breakpoints/{request}", func(w http.ResponseWriter, r *http.Request) {
		s, ok := g.Status(r.PathValue("request"))
		if !ok {
			http.Error(w, "no such breakpoint", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s)
	})
	mux.HandleFunc("DELETE /breakpoints/{request}", func(w http.ResponseWriter, r *http.Request) {
		g.Disarm(r.PathValue("request"))
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

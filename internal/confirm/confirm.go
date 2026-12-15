package confirm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/gate"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
)

const pollInterval = 10 * time.Millisecond

// confirmer replays the scenarios of one config.
type confirmer struct {
	cfg  Config
	db   *pgx.Conn
	http *http.Client
	log  func(format string, args ...any)
}

func newConfirmer(cfg Config, db *pgx.Conn, log func(string, ...any)) *confirmer {
	// A redirect is the end of a request. The page behind it would run under the
	// same request ID, and the gate could pause that instead.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &confirmer{cfg: cfg, db: db, http: client, log: log}
}

// Run replays every scenario and adds the outcomes to the report. It returns
// an error if the setup is wrong; a scenario that can't be forced is not an
// error but an inconclusive outcome.
func Run(ctx context.Context, cfg Config, report *analyze.Report, log func(format string, args ...any)) error {
	db, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database_url: %w", err)
	}
	defer db.Close(context.WithoutCancel(ctx))
	if _, err := db.Exec(ctx, "SET lock_timeout = '10s'"); err != nil {
		return err
	}
	c := newConfirmer(cfg, db, log)
	for _, s := range cfg.Scenarios {
		if err := c.runScenario(ctx, s, report); err != nil {
			return fmt.Errorf("scenario %q: %w", s.Name, err)
		}
	}
	analyze.Rank(report.Findings)
	return nil
}

// pausePoint is a read of request A to pause after.
type pausePoint struct {
	fingerprint string
	occurrence  int
}

func (c *confirmer) runScenario(ctx context.Context, s Scenario, report *analyze.Report) error {
	if s.PauseAfter != "" {
		parsed := sqlparse.Parse(s.PauseAfter, 0)
		if parsed.Reason == "syntax error" {
			return errors.New("pause_after is not valid SQL")
		}
		outcome, err := c.confirm(ctx, s, pausePoint{parsed.Fingerprint, 1})
		if err == nil {
			report.Checks = append(report.Checks, outcome)
		}
		return err
	}
	f, err := findingFor(s, report)
	if err != nil {
		return err
	}
	if f == nil {
		c.log("%s: skipped, there is no finding for %s", s.Name, s.Endpoint)
		report.Checks = append(report.Checks, analyze.Confirmation{
			Scenario: s.Name, Status: analyze.Inconclusive, Invariant: s.Invariant,
			Runs: []analyze.Run{{Status: analyze.Inconclusive, Detail: "no finding for " + s.Endpoint + ", and the scenario has no pause_after"}},
		})
		return nil
	}
	outcome, err := c.confirm(ctx, s, pausePoint{f.ReadFingerprint, f.ReadOccurrence})
	if err != nil {
		return err
	}
	// Several scenarios may try the same finding; one proof is enough.
	if f.Confirmation == nil || outcome.Status == analyze.Confirmed {
		f.Confirmation, f.Status = &outcome, outcome.Status
	}
	return nil
}

// findingFor returns the finding that the scenario is about, or nil if the
// endpoint has none.
func findingFor(s Scenario, report *analyze.Report) (*analyze.Finding, error) {
	var found *analyze.Finding
	var ids []string
	for i := range report.Findings {
		f := &report.Findings[i]
		if s.Finding != "" && f.ID == s.Finding || s.Finding == "" && f.Endpoint == s.Endpoint {
			found = f
			ids = append(ids, f.ID+" ("+f.Table+")")
		}
	}
	switch {
	case len(ids) > 1:
		return nil, fmt.Errorf("%s has several findings; set finding to one of %s", s.Endpoint, strings.Join(ids, ", "))
	case found == nil && s.Finding != "":
		return nil, fmt.Errorf("there is no finding %s", s.Finding)
	}
	return found, nil
}

func (c *confirmer) confirm(ctx context.Context, s Scenario, p pausePoint) (analyze.Confirmation, error) {
	out := analyze.Confirmation{Scenario: s.Name, Invariant: s.Invariant}
	for range c.cfg.Runs {
		run, err := c.replay(ctx, s, p)
		if err != nil {
			return out, err
		}
		if run.Status == analyze.Confirmed {
			out.Reproduced++
		}
		out.Runs = append(out.Runs, run)
	}
	out.Status = verdict(out.Runs)
	c.log("%s: %s", s.Name, strings.ReplaceAll(string(out.Status), "_", " "))
	return out, nil
}

// verdict picks the strongest result. One broken rule proves the race, no
// matter how often it takes.
func verdict(runs []analyze.Run) analyze.Status {
	for _, s := range []analyze.Status{analyze.Confirmed, analyze.Safe, analyze.NotReproduced} {
		if slices.ContainsFunc(runs, func(r analyze.Run) bool { return r.Status == s }) {
			return s
		}
	}
	return analyze.Inconclusive
}

type response struct {
	status int
	err    error
}

// replay runs request A up to the pause, then all of request B, then the rest
// of A. If B can't finish because it waits for a lock that A holds, the code
// is protected, and A continues at once.
func (c *confirmer) replay(ctx context.Context, s Scenario, p pausePoint) (analyze.Run, error) {
	var none analyze.Run
	if err := c.reset(ctx, s); err != nil {
		return none, err
	}
	// Requests must not outlive the run, or they would disturb the next one.
	ctx, cancel := context.WithTimeout(ctx, 4*c.cfg.Timeout)
	defer cancel()

	idA, idB := "interleave-a-"+rand.Text(), "interleave-b-"+rand.Text()
	if err := c.arm(ctx, idA, p); err != nil {
		return none, err
	}
	defer c.disarm(context.WithoutCancel(ctx), idA)

	doneA := c.send(ctx, s.RequestA, idA)
	pids, problem, err := c.waitForPause(ctx, idA, doneA)
	if err != nil || problem != "" {
		return inconclusive(problem), err
	}

	doneB := c.send(ctx, *s.RequestB, idB)
	b, waited, err := c.waitForB(ctx, doneB, pids)
	if err != nil {
		return none, err
	}
	stuck := b == nil && !waited
	if err := c.disarm(ctx, idA); err != nil {
		return none, err
	}
	if b == nil {
		b = wait(ctx, doneB)
	}
	a := wait(ctx, doneA)
	if err := errors.Join(a.err, b.err); err != nil {
		return inconclusive("a request failed: " + err.Error()), nil
	}

	run := analyze.Run{StatusA: a.status, StatusB: b.status}
	holds, err := c.invariantHolds(ctx, s)
	switch {
	case err != nil:
		return none, err
	case !holds:
		run.Status = analyze.Confirmed
	case waited:
		run.Status = analyze.Safe
	case stuck:
		run.Status = analyze.Inconclusive
		run.Detail = "request B did not finish while A was paused, but was not waiting for a database lock; the app may use a lock of its own"
	default:
		run.Status = analyze.NotReproduced
	}
	return run, nil
}

func inconclusive(detail string) analyze.Run {
	return analyze.Run{Status: analyze.Inconclusive, Detail: detail}
}

// reset seeds the data and makes sure that the rule holds before any request,
// since a wrong invariant would otherwise look like a race.
func (c *confirmer) reset(ctx context.Context, s Scenario) error {
	if c.cfg.seedSQL != "" {
		if _, err := c.db.PgConn().Exec(ctx, c.cfg.seedSQL).ReadAll(); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
	}
	holds, err := c.invariantHolds(ctx, s)
	if err == nil && !holds {
		err = errors.New("the invariant is already false before any request; check it and the seed")
	}
	return err
}

func (c *confirmer) invariantHolds(ctx context.Context, s Scenario) (bool, error) {
	var holds bool
	if err := c.db.QueryRow(ctx, s.Invariant).Scan(&holds); err != nil {
		return false, fmt.Errorf("invariant: %w", err)
	}
	return holds, nil
}

// waitForPause returns the backends of request A once it is held. problem says
// why A can't be held, if so.
func (c *confirmer) waitForPause(ctx context.Context, id string, done <-chan response) (pids []uint32, problem string, err error) {
	deadline := time.After(c.cfg.Timeout)
	for {
		status, err := c.status(ctx, id)
		if err != nil {
			return nil, "", err
		}
		switch status.State {
		case gate.Held:
			return status.PIDs, "", nil
		case gate.Failed:
			return nil, status.Reason, nil
		}
		select {
		case r := <-done:
			if r.err != nil {
				return nil, "request A failed: " + r.err.Error(), nil
			}
			// The status from above may be older than the response.
			if status, err = c.status(ctx, id); err != nil {
				return nil, "", err
			}
			if status.State == gate.Failed {
				return nil, status.Reason, nil
			}
			if status.State == gate.Armed {
				return nil, fmt.Sprintf("request A finished with HTTP %d but never ran the expected read; are its queries tagged with the request ID, and does the app connect through the proxy?", r.status), nil
			}
			return nil, fmt.Sprintf("request A finished with HTTP %d without another statement after the read", r.status), nil
		case <-deadline:
			return nil, "request A did not get to the pause in time", nil
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// waitForB returns B's response, or waited = true if B is blocked by a lock
// that one of A's backends holds. If neither happens in time, both are unset.
func (c *confirmer) waitForB(ctx context.Context, done <-chan response, pids []uint32) (b *response, waited bool, err error) {
	// A is the only request that is paused, so whoever it blocks is B.
	const blockedQuery = `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pg_blocking_pids(pid) && $1::int[])`
	deadline := time.After(c.cfg.Timeout)
	for {
		select {
		case r := <-done:
			return &r, false, nil
		case <-deadline:
			return nil, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(pollInterval):
		}
		if err := c.db.QueryRow(ctx, blockedQuery, pids).Scan(&waited); err != nil {
			return nil, false, fmt.Errorf("looking for lock waits: %w", err)
		}
		if waited {
			return nil, true, nil
		}
	}
}

func wait(ctx context.Context, done <-chan response) *response {
	select {
	case r := <-done:
		return &r
	case <-ctx.Done():
		return &response{err: ctx.Err()}
	}
}

// send starts a request and returns a channel that gets its response.
func (c *confirmer) send(ctx context.Context, r Request, id string) <-chan response {
	done := make(chan response, 1)
	go func() {
		status, err := c.do(ctx, r, id)
		done <- response{status, err}
	}()
	return done
}

func (c *confirmer) do(ctx context.Context, r Request, id string) (int, error) {
	var body []byte
	switch b := r.Body.(type) {
	case nil:
	case string:
		body = []byte(b)
	default:
		var err error
		if body, err = json.Marshal(b); err != nil {
			return 0, err
		}
	}
	method := r.Method
	if method == "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.Target, "/")+r.Path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range r.Headers {
		req.Header.Set(name, expandEnv(value))
	}
	req.Header.Set(c.cfg.RequestIDHeader, id)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, err
}

func (c *confirmer) arm(ctx context.Context, id string, p pausePoint) error {
	body, err := json.Marshal(gate.Breakpoint{
		Fingerprint: p.fingerprint, Occurrence: p.occurrence,
		TimeoutMS: (3 * c.cfg.Timeout).Milliseconds(),
	})
	if err != nil {
		return err
	}
	return c.control(ctx, http.MethodPut, id, body, nil)
}

func (c *confirmer) status(ctx context.Context, id string) (gate.Status, error) {
	var s gate.Status
	err := c.control(ctx, http.MethodGet, id, nil, &s)
	return s, err
}

func (c *confirmer) disarm(ctx context.Context, id string) error {
	return c.control(ctx, http.MethodDelete, id, nil, nil)
}

func (c *confirmer) control(ctx context.Context, method, id string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.cfg.ControlURL, "/")+"/breakpoints/"+id, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("control API: %w (is the proxy running with --control?)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("control API: %s: %s", resp.Status, bytes.TrimSpace(message))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

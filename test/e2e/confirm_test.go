package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/confirm"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/gate"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/proxy"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
)

// startConfirmSetup runs the shop behind a proxy with a gate and returns
// its demo config, pointed at them.
func startConfirmSetup(t *testing.T) confirm.Config {
	t.Helper()
	resetShop(t)
	g := gate.New()
	control := httptest.NewServer(g.Handler())
	t.Cleanup(control.Close)
	t.Setenv("CONTROL_URL", control.URL)
	t.Setenv("DATABASE_URL", dsn(postgresAddr))
	t.Setenv("SHOP_URL", startShop(t, startProxyWith(t, proxy.Config{Gate: g})).URL)
	cfg, err := confirm.Load("../../demo/buggyshop/interleave.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfirmBuggyShop(t *testing.T) {
	report := analyze.Analyze(traceLoad(t, "v1"), shopSchema(t))
	cfg := startConfirmSetup(t)
	if err := confirm.Run(t.Context(), cfg, &report, t.Logf); err != nil {
		t.Fatal(err)
	}

	if len(report.Findings) != 6 {
		t.Errorf("got %d findings, want 6", len(report.Findings))
	}
	for _, f := range report.Findings {
		if f.Status != analyze.Confirmed || f.Confirmation.Reproduced != cfg.Runs {
			t.Errorf("%s: %s, want confirmed in all %d runs: %+v", f.Endpoint, f.Status, cfg.Runs, f.Confirmation)
		}
	}

	// A lock makes the second request wait. The other two fixes let it
	// through, and the database rejects the first request instead.
	want := map[string]analyze.Status{
		"one coupon, two orders (fixed)":        analyze.Safe,
		"two transfers from one wallet (fixed)": analyze.Safe,
		"two buyers, one item in stock (fixed)": analyze.Safe,
		"both doctors leave (fixed)":            analyze.NotReproduced,
		"two signups with one name (fixed)":     analyze.NotReproduced,
		"one order, two refunds (fixed)":        analyze.Safe,
	}
	if len(report.Checks) != len(want) {
		t.Errorf("got %d checks, want %d", len(report.Checks), len(want))
	}
	for _, c := range report.Checks {
		for i, r := range c.Runs {
			if r.Status != want[c.Scenario] {
				t.Errorf("%s, run %d: got %+v, want %s", c.Scenario, i+1, r, want[c.Scenario])
			}
		}
	}
}

func oneScenario(cfg confirm.Config, s confirm.Scenario) confirm.Config {
	if s.RequestB == nil {
		s.RequestB = &s.RequestA
	}
	cfg.Scenarios, cfg.Runs, cfg.Timeout = []confirm.Scenario{s}, 1, time.Second
	return cfg
}

// Every way in which a scenario can't be forced must say so instead of
// passing as safe.
func TestConfirmInconclusive(t *testing.T) {
	cfg := startConfirmSetup(t)
	redeemV1 := confirm.Request{Path: "/v1/coupons/redeem", Body: map[string]any{"code": "SAVE50", "user_id": 1}}
	tests := []struct{ name, pauseAfter, path, want string }{
		{"the read never runs", "SELECT 1 FROM orders", redeemV1.Path, "never ran the expected read"},
		{"nothing follows the read", "INSERT INTO orders (user_id, coupon_code, amount) VALUES ($1, $2, $3) RETURNING id", redeemV1.Path, "without another statement"},
		{"no finding", "", redeemV1.Path, "no finding"},
		{"not found", "SELECT 1", "/nope", "HTTP 404"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := redeemV1
			req.Path = tt.path
			var report analyze.Report
			err := confirm.Run(t.Context(), oneScenario(cfg, confirm.Scenario{Name: "x", RequestA: req, PauseAfter: tt.pauseAfter, Invariant: "SELECT true"}), &report, t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			if c := report.Checks[0]; c.Status != analyze.Inconclusive || !strings.Contains(c.Runs[0].Detail, tt.want) {
				t.Errorf("got %+v, want inconclusive because %q", c, tt.want)
			}
		})
	}
}

// The invariant belongs to one race. Pausing somewhere else in the request
// could break it too and would then blame the wrong code.
func TestConfirmNeedsToKnowWhichFinding(t *testing.T) {
	cfg := startConfirmSetup(t)
	read := sqlparse.Parse("SELECT used, discount FROM coupons WHERE code = $1", 0).Fingerprint
	finding := analyze.Finding{Endpoint: "/v1/coupons/redeem", Table: "coupons", ReadFingerprint: read, ReadOccurrence: 1}
	one, two := finding, finding
	one.ID, two.ID = "one", "two"
	s := confirm.Scenario{Name: "x", Endpoint: one.Endpoint,
		RequestA:  confirm.Request{Path: "/v1/coupons/redeem", Body: `{"code":"SAVE50","user_id":1}`},
		Invariant: "SELECT count(*) <= 1 FROM orders WHERE coupon_code = 'SAVE50'"}

	report := analyze.Report{Findings: []analyze.Finding{one, two}}
	err := confirm.Run(t.Context(), oneScenario(cfg, s), &report, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "one") || !strings.Contains(err.Error(), "two") {
		t.Errorf("got error %v, want one that lists both findings", err)
	}
	s.Finding = "two"
	if err := confirm.Run(t.Context(), oneScenario(cfg, s), &report, t.Logf); err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if (f.Status == analyze.Confirmed) != (f.ID == "two") {
			t.Errorf("finding %s: status %q", f.ID, f.Status)
		}
	}
	s.Finding = "three"
	if err := confirm.Run(t.Context(), oneScenario(cfg, s), &report, t.Logf); err == nil {
		t.Error("accepted an unknown finding")
	}
}

// A lock inside the app is invisible to the database. B hangs until A goes on,
// and that must not count as reproduced or as a database lock.
func TestConfirmWithALockInsideTheApp(t *testing.T) {
	cfg := startConfirmSetup(t)
	var mu sync.Mutex
	shop := cfg.Target
	locked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, shop+r.URL.Path, r.Body)
		req.Header = r.Header
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
	}))
	defer locked.Close()
	cfg.Target = locked.URL
	var report analyze.Report
	err := confirm.Run(t.Context(), oneScenario(cfg, confirm.Scenario{
		Name: "x", RequestA: confirm.Request{Path: "/v1/coupons/redeem", Body: `{"code":"SAVE50","user_id":1}`},
		PauseAfter: "SELECT used, discount FROM coupons WHERE code = $1",
		Invariant:  "SELECT count(*) <= 1 FROM orders WHERE coupon_code = 'SAVE50'",
	}), &report, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if r := report.Checks[0].Runs[0]; r.Status != analyze.Inconclusive || !strings.Contains(r.Detail, "lock of its own") {
		t.Errorf("got %+v", r)
	}
}

func TestConfirmRejectsAWrongSetup(t *testing.T) {
	cfg := startConfirmSetup(t)
	valid := confirm.Scenario{Name: "x", RequestA: confirm.Request{Path: "/v1/signup", Body: `{"username":"a"}`},
		PauseAfter: "SELECT count(*) FROM users_v1 WHERE username = $1", Invariant: "SELECT true"}
	tests := []struct {
		name   string
		change func(*confirm.Config, *confirm.Scenario)
		want   string
	}{
		{"invariant is false from the start", func(_ *confirm.Config, s *confirm.Scenario) { s.Invariant = "SELECT false" }, "already false"},
		{"invariant is not a query", func(_ *confirm.Config, s *confirm.Scenario) { s.Invariant = "SELEC" }, "invariant"},
		{"pause_after is not SQL", func(_ *confirm.Config, s *confirm.Scenario) { s.PauseAfter = "SELEC" }, "pause_after"},
		{"no control API", func(c *confirm.Config, _ *confirm.Scenario) { c.ControlURL = "http://127.0.0.1:1" }, "--control"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, c := valid, cfg
			tt.change(&c, &s)
			err := confirm.Run(t.Context(), oneScenario(c, s), &analyze.Report{}, t.Logf)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want one about %q", err, tt.want)
			}
		})
	}
}

// A killed confirmer can't clean up; gate.TestTimeoutReleases covers that.
func TestNothingStaysPausedWhenInterrupted(t *testing.T) {
	cfg := startConfirmSetup(t)
	ctx, interrupt := context.WithCancel(t.Context())
	held := make(chan error, 1)
	go func() {
		held <- confirm.Run(ctx, oneScenario(cfg, confirm.Scenario{Name: "x",
			RequestA:   confirm.Request{Path: "/v1/coupons/redeem", Body: `{"code":"SAVE50","user_id":1}`},
			RequestB:   &confirm.Request{Method: "GET", Path: "/healthz"},
			PauseAfter: "SELECT used, discount FROM coupons WHERE code = $1", Invariant: "SELECT true"}), &analyze.Report{}, t.Logf)
	}()
	time.Sleep(50 * time.Millisecond)
	interrupt()
	<-held
	conn := connect(t, dsn(postgresAddr), pgx.QueryExecModeSimpleProtocol)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var open int
		if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE state LIKE 'idle in transaction%'").Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d transactions are still open", open)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	load := func(content string) (confirm.Config, error) {
		path := filepath.Join(t.TempDir(), "interleave.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return confirm.Load(path)
	}
	t.Setenv("DB", "postgres://x")
	cfg, err := load("target: http://a\ndatabase_url: ${DB}\ncontrol_url: ${UNSET_URL:-http://c}\nscenarios:\n- {name: n, request_a: {path: '/a?b=1'}, invariant: SELECT true}\n")
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Scenarios[0]; cfg.DatabaseURL != "postgres://x" || cfg.ControlURL != "http://c" || cfg.Runs != 5 || s.Endpoint != "/a" || s.RequestB.Path != "/a?b=1" {
		t.Errorf("got %+v", cfg)
	}
	for _, bad := range []string{"", "targt: x", "target: http://a", "target: a\ndatabase_url: b\ncontrol_url: c\nruns: 0\nscenarios: [{name: n}]"} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

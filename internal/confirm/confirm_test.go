package confirm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
)

const validConfig = `
target: ${TEST_TARGET:-http://app}
database_url: postgres://db
control_url: http://proxy
seed: seed.sql
scenarios:
  - name: twice
    request_a: {path: "/redeem?x=1", body: {code: A}}
    invariant: SELECT true
`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seed.sql"), []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "interleave.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFillsInDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Target != "http://app" || cfg.Runs != 5 || cfg.Timeout != 5*time.Second || cfg.RequestIDHeader != "X-Request-ID" || cfg.seedSQL != "SELECT 1" {
		t.Errorf("config = %+v", cfg)
	}
	if s := cfg.Scenarios[0]; s.Endpoint != "/redeem" || s.RequestB.Path != s.RequestA.Path {
		t.Errorf("scenario = %+v", s)
	}
	t.Setenv("TEST_TARGET", "http://other")
	if cfg, err = Load(writeConfig(t, validConfig)); err != nil || cfg.Target != "http://other" {
		t.Errorf("target = %q, err = %v", cfg.Target, err)
	}
}

func TestLoadRejectsMistakes(t *testing.T) {
	tests := []struct{ name, old, new, want string }{
		{"missing value", "target: ${TEST_TARGET:-http://app}", "", "target is missing"},
		{"missing rule", "    invariant: SELECT true", "", "invariant is missing"},
		{"unknown field", "seed:", "sead:", "sead"},
		{"no seed file", "seed.sql", "other.sql", "other.sql"},
		{"timeout too long", "seed:", "timeout: 31s\nseed:", "timeout"},
		{"no runs", "seed:", "runs: 0\nseed:", "runs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, strings.Replace(validConfig, tt.old, tt.new, 1)))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want one about %q", err, tt.want)
			}
		})
	}
}

func TestFindingFor(t *testing.T) {
	report := &analyze.Report{Findings: []analyze.Finding{
		{ID: "one", Endpoint: "/a"}, {ID: "two", Endpoint: "/b"}, {ID: "three", Endpoint: "/b"},
	}}
	tests := []struct {
		name     string
		scenario Scenario
		want     string // ID of the finding
		wantErr  string
	}{
		{"the only one", Scenario{Endpoint: "/a"}, "one", ""},
		{"none", Scenario{Endpoint: "/c"}, "", ""},
		{"several", Scenario{Endpoint: "/b"}, "", "several findings"},
		{"chosen by ID", Scenario{Endpoint: "/b", Finding: "three"}, "three", ""},
		{"wrong ID", Scenario{Endpoint: "/a", Finding: "four"}, "", "no finding four"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := findingFor(tt.scenario, report)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			got := ""
			if f != nil {
				got = f.ID
			}
			if err != nil || got != tt.want {
				t.Errorf("finding = %q, err = %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestVerdictPrefersProof(t *testing.T) {
	run := func(s analyze.Status) analyze.Run { return analyze.Run{Status: s} }
	tests := []struct {
		runs []analyze.Run
		want analyze.Status
	}{
		{[]analyze.Run{run(analyze.Safe), run(analyze.Confirmed), run(analyze.Inconclusive)}, analyze.Confirmed},
		{[]analyze.Run{run(analyze.NotReproduced), run(analyze.Safe)}, analyze.Safe},
		{[]analyze.Run{run(analyze.Inconclusive), run(analyze.NotReproduced)}, analyze.NotReproduced},
		{[]analyze.Run{run(analyze.Inconclusive)}, analyze.Inconclusive},
	}
	for _, tt := range tests {
		if got := verdict(tt.runs); got != tt.want {
			t.Errorf("verdict(%v) = %s, want %s", tt.runs, got, tt.want)
		}
	}
}

// A redirect is the end of the request. Following it would run the next page
// under the same request ID, and the gate could pause that instead.
func TestRequestsDoNotFollowRedirects(t *testing.T) {
	var paths []string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Request-ID"))
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer app.Close()
	c := newConfirmer(Config{Target: app.URL, RequestIDHeader: "X-Request-ID"}, nil, t.Logf)
	status, err := c.do(context.Background(), Request{Path: "/form", Body: "a=1"}, "id-1")
	if err != nil || status != http.StatusFound || len(paths) != 1 || paths[0] != "POST /form id-1" {
		t.Errorf("status = %d, err = %v, requests = %q", status, err, paths)
	}
}

package report

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func sample() analyze.Report {
	return analyze.Report{
		Requests:  3,
		HasSchema: true,
		Endpoints: []analyze.Endpoint{{Name: "/redeem", Requests: 2}, {Name: "/signup", Requests: 1}},
		Coverage:  trace.Coverage{Statements: 8, Understood: 7, NotUnderstood: map[string]int{"join": 1}, Gaps: 1},
		Findings: []analyze.Finding{
			{
				ID: "lost-update-1", Type: analyze.LostUpdate, Status: analyze.Confirmed, Confidence: analyze.High,
				Endpoint: "/redeem", RacesWith: []string{"/redeem", "/reset"}, Table: "coupons", Columns: []string{"used"},
				ReadSQL: "SELECT used FROM coupons", WriteSQL: "UPDATE coupons SET used = true",
				Steps: []analyze.Step{{Request: "A", SQL: "SELECT used\n  FROM coupons", Note: "A looks"}, {Request: "B", SQL: "UPDATE coupons SET used = true"}},
				Fix:   "Add FOR UPDATE.", Requests: 2, EndpointRequests: 2,
				Confirmation: &analyze.Confirmation{Scenario: "coupon", Status: analyze.Confirmed, Invariant: "SELECT count(*) <= 1 FROM orders", Reproduced: 1,
					Runs: []analyze.Run{{Status: analyze.Confirmed, StatusA: 200, StatusB: 200}, {Status: analyze.Inconclusive, Detail: "timed out"}}},
			},
			{
				ID: "insert-race-2", Type: analyze.InsertRace, Status: analyze.Potential, Confidence: analyze.Low,
				Endpoint: "/signup", RacesWith: []string{"/signup"}, Table: "users", Columns: []string{"name"},
				Steps: []analyze.Step{{Request: "A", SQL: "SELECT '<script>alert(1)</script>'"}}, Fix: "Create a unique index.",
				Requests: 1, EndpointRequests: 1,
			},
		},
		Checks: []analyze.Confirmation{{Scenario: "coupon v2", Status: analyze.Safe, Invariant: "SELECT true", Runs: []analyze.Run{{Status: analyze.Safe, StatusA: 200, StatusB: 409}}}},
	}
}

func TestGolden(t *testing.T) {
	for _, format := range []string{"text", "html"} {
		t.Run(format, func(t *testing.T) {
			var got bytes.Buffer
			if err := Write(&got, sample(), format); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "report."+format)
			if *update {
				os.MkdirAll("testdata", 0o755)
				os.WriteFile(path, got.Bytes(), 0o644)
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Errorf("output differs from %s; run go test ./internal/report -update and check the diff\n%s", path, got.String())
			}
		})
	}
}

func TestHTMLEscapesSQL(t *testing.T) {
	var got strings.Builder
	if err := Write(&got, sample(), "html"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.String(), "<script>") {
		t.Error("SQL from the app ended up as markup")
	}
}

func TestJSONRoundTrip(t *testing.T) {
	var file bytes.Buffer
	if err := Write(&file, sample(), "json"); err != nil {
		t.Fatal(err)
	}
	got, err := ReadJSON(&file)
	if err != nil || !reflect.DeepEqual(got, sample()) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestEmptyReport(t *testing.T) {
	var got strings.Builder
	if err := Write(&got, analyze.Report{}, "text"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.String(), "No races found") || !strings.Contains(got.String(), "No schema") {
		t.Errorf("got %s", got.String())
	}
}

func TestUnknownFormat(t *testing.T) {
	if err := Write(&bytes.Buffer{}, sample(), "pdf"); err == nil {
		t.Error("no error")
	}
}

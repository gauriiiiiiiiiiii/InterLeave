package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
)

// confirm may run for minutes, so a typo in the output flags must be found
// before it starts.
func TestOutputIsCheckedFirst(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.html")
	if err := os.WriteFile(old, []byte("old report"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		out  output
		ok   bool
	}{
		{"defaults", output{}, true},
		{"new file", output{file: filepath.Join(dir, "new.json")}, true},
		{"existing file", output{file: old}, true},
		{"unknown format", output{format: "htm"}, false},
		{"no such directory", output{file: filepath.Join(dir, "missing", "r.html")}, false},
	}
	for _, tt := range tests {
		if err := tt.out.check(); (err == nil) != tt.ok {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
	if data, _ := os.ReadFile(old); string(data) != "old report" {
		t.Errorf("the check changed an existing report to %q", data)
	}
}

func TestRaceError(t *testing.T) {
	finding := func(s analyze.Status) []analyze.Finding { return []analyze.Finding{{Status: s}} }
	tests := []struct {
		name   string
		report analyze.Report
		want   string
	}{
		{"nothing found", analyze.Report{}, ""},
		{"only suspected", analyze.Report{Findings: finding(analyze.Potential)}, ""},
		{"protected", analyze.Report{Findings: finding(analyze.Safe)}, ""},
		{"proved", analyze.Report{Findings: finding(analyze.Confirmed)}, "races confirmed: 1"},
		{"proved without a finding", analyze.Report{Findings: finding(analyze.Confirmed),
			Checks: []analyze.Confirmation{{Status: analyze.Confirmed}, {Status: analyze.Safe}}}, "races confirmed: 2"},
	}
	for _, tt := range tests {
		got := ""
		if err := raceError(tt.report); err != nil {
			got = err.Error()
		}
		if got != tt.want {
			t.Errorf("%s: error = %q, want %q", tt.name, got, tt.want)
		}
	}
}

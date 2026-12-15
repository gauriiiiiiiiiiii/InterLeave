package main

import (
	"os"
	"path/filepath"
	"testing"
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

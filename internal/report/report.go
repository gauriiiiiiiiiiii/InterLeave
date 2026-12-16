// Package report renders analysis results for people and for other programs.
package report

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
)

// Formats lists what Write accepts.
var Formats = []string{"text", "json", "html"}

// Write renders r in one of Formats.
func Write(w io.Writer, r analyze.Report, format string) error {
	switch format {
	case "text":
		return writeText(w, r)
	case "json":
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	case "html":
		return page.Execute(w, r)
	}
	return fmt.Errorf("unknown format %q, want one of %s", format, strings.Join(Formats, ", "))
}

// ReadJSON loads a report that Write saved as JSON.
func ReadJSON(r io.Reader) (analyze.Report, error) {
	var report analyze.Report
	err := json.NewDecoder(r).Decode(&report)
	return report, err
}

func writeText(w io.Writer, r analyze.Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", headline(r))
	fmt.Fprintf(&b, "%s\n", basis(r))
	for _, warning := range warnings(r) {
		fmt.Fprintf(&b, "Note: %s\n", warning)
	}
	for i, f := range r.Findings {
		fmt.Fprintf(&b, "\n%d. [%s] %s in %s\n", i+1, strings.ToUpper(label(f.Status)), f.Type.Title(), f.Endpoint)
		fmt.Fprintf(&b, "   item:       %s.%s\n", f.Table, strings.Join(f.Columns, ", "))
		fmt.Fprintf(&b, "   races with: %s\n", strings.Join(f.RacesWith, ", "))
		fmt.Fprintf(&b, "   seen in:    %d of %d requests, confidence %s, id %s\n", f.Requests, f.EndpointRequests, f.Confidence, f.ID)
		if f.Confirmation != nil {
			fmt.Fprintf(&b, "   replayed:   %s\n", outcome(*f.Confirmation))
		}
		b.WriteString("   what goes wrong:\n")
		for n, s := range f.Steps {
			fmt.Fprintf(&b, "     %d. %s: %s\n", n+1, s.Request, oneLine(s.SQL))
			if s.Note != "" {
				fmt.Fprintf(&b, "           (%s)\n", s.Note)
			}
		}
		fmt.Fprintf(&b, "   fix: %s\n", f.Fix)
	}
	if len(r.Checks) > 0 {
		b.WriteString("\nOther scenarios\n")
		for _, c := range r.Checks {
			fmt.Fprintf(&b, "  [%s] %s: %s\n", strings.ToUpper(label(c.Status)), c.Scenario, outcome(c))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func headline(r analyze.Report) string {
	if len(r.Findings) == 0 {
		return "No races found."
	}
	counts := map[analyze.Status]int{}
	for _, f := range r.Findings {
		counts[f.Status]++
	}
	var parts []string
	for _, s := range []analyze.Status{analyze.Confirmed, analyze.Potential, analyze.Inconclusive, analyze.NotReproduced, analyze.Safe} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], label(s)))
		}
	}
	return fmt.Sprintf("%d %s: %s.", len(r.Findings), plural(len(r.Findings), "finding"), strings.Join(parts, ", "))
}

// basis says how much traffic the result rests on.
func basis(r analyze.Report) string {
	return fmt.Sprintf("Based on %d %s to %d %s. Understood %d of %d SQL statements (%.1f%%).",
		r.Requests, plural(r.Requests, "request"), len(r.Endpoints), plural(len(r.Endpoints), "endpoint"),
		r.Coverage.Understood, r.Coverage.Statements, r.Coverage.Percent())
}

func warnings(r analyze.Report) []string {
	var out []string
	if len(r.Coverage.NotUnderstood) > 0 {
		var reasons []string
		for _, reason := range slices.Sorted(maps.Keys(r.Coverage.NotUnderstood)) {
			reasons = append(reasons, fmt.Sprintf("%s (%d)", reason, r.Coverage.NotUnderstood[reason]))
		}
		out = append(out, "statements not understood were skipped: "+strings.Join(reasons, ", "))
	}
	if r.Coverage.Gaps > 0 {
		out = append(out, fmt.Sprintf("the proxy lost traffic %d %s, so some requests are incomplete", r.Coverage.Gaps, plural(r.Coverage.Gaps, "time")))
	}
	if r.Hidden > 0 {
		out = append(out, fmt.Sprintf("%d %s below the chosen confidence not shown", r.Hidden, plural(r.Hidden, "finding")))
	}
	if !r.HasSchema {
		out = append(out, "No schema was given, so unique indexes are unknown and insert races may be false alarms")
	}
	return out
}

func outcome(c analyze.Confirmation) string {
	s := fmt.Sprintf("rule broken in %d of %d runs", c.Reproduced, len(c.Runs))
	waited := 0
	details, statusA, statusB := map[string]bool{}, map[int]bool{}, map[int]bool{}
	for _, r := range c.Runs {
		if r.Status == analyze.Safe {
			waited++
		}
		if r.Detail != "" {
			details[r.Detail] = true
		}
		if r.StatusA != 0 {
			statusA[r.StatusA], statusB[r.StatusB] = true, true
		}
	}
	if waited > 0 {
		s += fmt.Sprintf(", request B had to wait for a lock in %d", waited)
	}
	if len(statusA) > 0 {
		// Shows requests that never did their work, for example for lack of a login.
		s += fmt.Sprintf(", HTTP %s for A and %s for B", joinCodes(statusA), joinCodes(statusB))
	}
	if len(details) > 0 {
		s += " (" + strings.Join(slices.Sorted(maps.Keys(details)), "; ") + ")"
	}
	return s
}

func joinCodes(codes map[int]bool) string {
	var parts []string
	for _, code := range slices.Sorted(maps.Keys(codes)) {
		parts = append(parts, strconv.Itoa(code))
	}
	return strings.Join(parts, "/")
}

func label(s analyze.Status) string { return strings.ReplaceAll(string(s), "_", " ") }

func oneLine(sql string) string { return strings.Join(strings.Fields(sql), " ") }

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}

//go:embed page.html
var pageSource string

var page = template.Must(template.New("page").Funcs(template.FuncMap{
	"headline": headline, "basis": basis, "warnings": warnings, "outcome": outcome, "label": label, "join": strings.Join,
}).Parse(pageSource))

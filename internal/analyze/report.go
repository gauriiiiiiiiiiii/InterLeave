// Package analyze finds read-then-write patterns that are unsafe when two
// requests run at the same time.
package analyze

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

// Type is one of the four race patterns.
type Type string

const (
	LostUpdate Type = "lost_update"
	ScopeBug   Type = "scope_bug"
	InsertRace Type = "insert_race"
	WriteSkew  Type = "write_skew"
)

// Title returns the pattern's name for people.
func (t Type) Title() string {
	switch t {
	case LostUpdate:
		return "Lost update"
	case ScopeBug:
		return "Scope bug"
	case InsertRace:
		return "Insert race"
	case WriteSkew:
		return "Write skew"
	}
	return string(t)
}

// Status says what is known about a finding. Analysis alone only yields
// Potential; the others come from confirm mode.
type Status string

const (
	Confirmed     Status = "confirmed"      // the business rule was broken
	Potential     Status = "potential"      // not tried
	Inconclusive  Status = "inconclusive"   // tried, but the timing could not be forced
	NotReproduced Status = "not_reproduced" // forced, and the rule held
	Safe          Status = "safe"           // the second request waited for a lock
)

type Confidence string

const (
	High   Confidence = "high"
	Medium Confidence = "medium"
	Low    Confidence = "low"
)

var confidences = []Confidence{High, Medium, Low}

// Step is one line of the order of events that goes wrong.
type Step struct {
	Request string `json:"request"` // "A" or "B"
	SQL     string `json:"sql"`
	Note    string `json:"note,omitempty"`
}

// Finding is a read and a later write of one endpoint that another request can
// get in between.
type Finding struct {
	ID         string     `json:"id"` // stable between runs
	Type       Type       `json:"type"`
	Status     Status     `json:"status"`
	Confidence Confidence `json:"confidence"`
	Endpoint   string     `json:"endpoint"`
	RacesWith  []string   `json:"races_with"` // endpoints that can be the other request
	Table      string     `json:"table"`
	Columns    []string   `json:"columns"`
	ReadSQL    string     `json:"read_sql"`
	WriteSQL   string     `json:"write_sql"`
	Steps      []Step     `json:"steps"`
	Fix        string     `json:"fix"`

	// ReadFingerprint and ReadOccurrence say where confirm mode must pause.
	ReadFingerprint string `json:"read_fingerprint"`
	ReadOccurrence  int    `json:"read_occurrence"`

	Requests         int           `json:"requests"`          // requests that showed the pattern
	EndpointRequests int           `json:"endpoint_requests"` // all requests of the endpoint
	Confirmation     *Confirmation `json:"confirmation,omitempty"`
}

// Confirmation is the outcome of replaying one scenario several times.
type Confirmation struct {
	Scenario   string `json:"scenario"`
	Status     Status `json:"status"`
	Invariant  string `json:"invariant"`
	Reproduced int    `json:"reproduced"` // runs that broke the invariant
	Runs       []Run  `json:"runs"`
}

// Run is one replay of two overlapping requests.
type Run struct {
	Status  Status `json:"status"`
	StatusA int    `json:"http_status_a,omitempty"`
	StatusB int    `json:"http_status_b,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

type Endpoint struct {
	Name     string `json:"name"`
	Requests int    `json:"requests"`
}

type Report struct {
	Requests  int            `json:"requests"`
	Endpoints []Endpoint     `json:"endpoints"`
	Coverage  trace.Coverage `json:"coverage"`
	HasSchema bool           `json:"has_schema"`
	Findings  []Finding      `json:"findings"`
	Hidden    int            `json:"hidden,omitempty"` // findings removed by DropBelow
	// Checks are confirm scenarios that don't belong to a finding, such as a
	// test that fixed code is safe.
	Checks []Confirmation `json:"checks,omitempty"`
}

// DropBelow removes findings with less confidence than min.
func (r *Report) DropBelow(min Confidence) error {
	limit := slices.Index(confidences, min)
	if limit < 0 {
		return fmt.Errorf("unknown confidence %q, want high, medium or low", min)
	}
	before := len(r.Findings)
	r.Findings = slices.DeleteFunc(r.Findings, func(f Finding) bool { return slices.Index(confidences, f.Confidence) > limit })
	r.Hidden += before - len(r.Findings)
	return nil
}

// Rank sorts findings by status, then confidence, then type, then how busy the
// endpoint is.
func Rank(findings []Finding) {
	statuses := []Status{Confirmed, Potential, Inconclusive, NotReproduced, Safe}
	types := []Type{LostUpdate, ScopeBug, InsertRace, WriteSkew}
	slices.SortStableFunc(findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(slices.Index(statuses, a.Status), slices.Index(statuses, b.Status)),
			cmp.Compare(slices.Index(confidences, a.Confidence), slices.Index(confidences, b.Confidence)),
			cmp.Compare(slices.Index(types, a.Type), slices.Index(types, b.Type)),
			cmp.Compare(b.EndpointRequests, a.EndpointRequests),
			cmp.Compare(a.Endpoint, b.Endpoint),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

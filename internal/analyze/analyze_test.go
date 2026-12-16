package analyze

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/catalog"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

var schema = catalog.Schema{
	"coupons": {Columns: []string{"id", "code", "used", "discount"}, Unique: [][]string{{"id"}, {"code"}}},
	"doctors": {Columns: []string{"id", "shift", "on_call"}, Unique: [][]string{{"id"}}},
	"users":   {Columns: []string{"id", "name"}, Unique: [][]string{{"id"}}},
	"members": {Columns: []string{"id", "org", "name"}, Unique: [][]string{{"id"}, {"org", "name"}}},
	"limits":  {Columns: []string{"id", "max"}, Unique: [][]string{{"id"}}},
}

// request turns a script into records of one request. Steps run in autocommit
// unless they are between BEGIN and COMMIT. A step may end in " -> none" for an
// empty result or " -> col=value ..." for the single row it returned.
func request(n int, route string, steps ...string) []trace.Record {
	var records []trace.Record
	txn, inTxn := int64(1), false
	for i, step := range steps {
		sql, result, _ := strings.Cut(step, " -> ")
		e := protocol.Event{Kind: protocol.KindStatement, Txn: txn, Rows: 1,
			SQL:   fmt.Sprintf("%s /*route='%s',req='%d'*/", sql, route, n),
			Start: time.Date(2026, 1, 1, 0, 0, n, i, time.UTC)}
		if result == "none" {
			e.Rows = 0
		} else if result != "" {
			e.Row = map[string]string{}
			for _, pair := range strings.Fields(result) {
				k, v, _ := strings.Cut(pair, "=")
				e.Row[k] = v
			}
		}
		records = append(records, trace.Record{Conn: uint64(n), Event: e})
		switch {
		case strings.HasPrefix(sql, "BEGIN"):
			inTxn = true
		case sql == "COMMIT":
			inTxn = false
		}
		if !inTxn {
			txn++
		}
	}
	return records
}

func run(s catalog.Schema, requests ...[]trace.Record) Report {
	var all []trace.Record
	for _, r := range requests {
		all = append(all, r...)
	}
	return Analyze(trace.Build(all), s)
}

func TestRulesWithinOneEndpoint(t *testing.T) {
	const (
		readUsed   = "SELECT used FROM coupons WHERE code = 'A'"
		writeUsed  = "UPDATE coupons SET used = true WHERE code = 'A'"
		countShift = "SELECT count(*) FROM doctors WHERE shift = 1 AND on_call -> count=2"
		leave      = "UPDATE doctors SET on_call = false WHERE id = 7"
		findName   = "SELECT id FROM users WHERE name = 'bo' -> none"
		addName    = "INSERT INTO users (name) VALUES ('bo')"
	)
	tests := []struct {
		name  string
		steps []string
		want  []Type
	}{
		// Lost update.
		{"read then write in one transaction", []string{"BEGIN", readUsed, writeUsed, "COMMIT"}, []Type{LostUpdate}},
		{"FOR UPDATE protects", []string{"BEGIN", readUsed + " FOR UPDATE", writeUsed, "COMMIT"}, nil},
		{"FOR SHARE protects: the second writer deadlocks", []string{"BEGIN", readUsed + " FOR SHARE", writeUsed, "COMMIT"}, nil},
		{"FOR KEY SHARE does not protect", []string{"BEGIN", readUsed + " FOR KEY SHARE", writeUsed, "COMMIT"}, []Type{LostUpdate}},
		{"reading again with a lock protects", []string{"BEGIN", readUsed, readUsed + " FOR UPDATE", writeUsed, "COMMIT"}, nil},
		{"conditional update", []string{"BEGIN", readUsed, writeUsed + " AND used = false", "COMMIT"}, nil},
		{"optimistic version column", []string{"BEGIN", "SELECT * FROM coupons WHERE id = 1",
			"UPDATE coupons SET used = true, version = 5 WHERE id = 1 AND version = 4", "COMMIT"}, nil},
		{"an unrelated extra condition does not protect", []string{"BEGIN", "SELECT used, discount FROM coupons WHERE id = 1",
			"UPDATE coupons SET used = true WHERE id = 1 AND discount = 5", "COMMIT"}, []Type{LostUpdate}},
		{"atomic update", []string{"BEGIN", "SELECT discount FROM coupons WHERE id = 1",
			"UPDATE coupons SET discount = discount - 1 WHERE id = 1", "COMMIT"}, nil},
		{"repeatable read", []string{"BEGIN ISOLATION LEVEL REPEATABLE READ", readUsed, writeUsed, "COMMIT"}, nil},
		{"different rows", []string{"BEGIN", readUsed, "UPDATE coupons SET used = true WHERE code = 'B'", "COMMIT"}, nil},
		{"different columns", []string{"BEGIN", readUsed, "UPDATE coupons SET discount = 1 WHERE code = 'A'", "COMMIT"}, nil},
		{"read by code, written by id of the returned row", []string{"BEGIN", "SELECT id, used FROM coupons WHERE code = 'A' -> id=3 used=f",
			"UPDATE coupons SET used = true WHERE id = 3", "COMMIT"}, []Type{LostUpdate}},
		{"read by code, written by another id", []string{"BEGIN", "SELECT id, used FROM coupons WHERE code = 'A' -> id=3 used=f",
			"UPDATE coupons SET used = true WHERE id = 4", "COMMIT"}, nil},
		{"own earlier write holds the lock", []string{"BEGIN", "UPDATE coupons SET discount = 1 WHERE code = 'A'", readUsed, writeUsed, "COMMIT"}, nil},
		{"nobody else sees a row inserted in the same transaction", []string{"BEGIN", "INSERT INTO coupons (code, used) VALUES ('A', false)", readUsed, writeUsed, "COMMIT"}, nil},
		{"a new row known by its returned id", []string{"BEGIN", "INSERT INTO coupons (used) VALUES (false) RETURNING id -> id=3",
			"SELECT used FROM coupons WHERE id = 3", "UPDATE coupons SET used = true WHERE id = 3", "COMMIT"}, nil},
		{"inserting another row does not protect", []string{"BEGIN", "INSERT INTO coupons (used) VALUES (false) RETURNING id -> id=4",
			"SELECT used FROM coupons WHERE id = 3", "UPDATE coupons SET used = true WHERE id = 3", "COMMIT"}, []Type{LostUpdate}},
		{"others see a new row after the commit", []string{"INSERT INTO coupons (used) VALUES (false) RETURNING id -> id=3",
			"BEGIN", "SELECT used FROM coupons WHERE id = 3", "UPDATE coupons SET used = true WHERE id = 3", "COMMIT"}, []Type{LostUpdate}},
		{"an insert that did nothing holds no lock", []string{"BEGIN", "INSERT INTO coupons (code, used) VALUES ('A', false) ON CONFLICT DO NOTHING -> none",
			readUsed, writeUsed, "COMMIT"}, []Type{LostUpdate}},
		{"an update that matched nothing holds no lock", []string{"BEGIN", "UPDATE coupons SET used = true WHERE code = 'A' AND discount > 5 -> none",
			readUsed, writeUsed, "COMMIT"}, []Type{LostUpdate}},
		{"write before read", []string{"BEGIN", writeUsed, readUsed, "COMMIT"}, nil},
		{"a read that found nothing protects nothing", []string{"BEGIN", readUsed + " -> none", writeUsed, "COMMIT"}, nil},
		{"delete after read", []string{"BEGIN", readUsed, "DELETE FROM coupons WHERE code = 'A'", "COMMIT"}, nil},

		// Scope bug.
		{"autocommit", []string{readUsed, writeUsed}, []Type{ScopeBug}},
		{"a lock is gone when its transaction ends", []string{readUsed + " FOR UPDATE", "BEGIN", writeUsed, "COMMIT"}, []Type{ScopeBug}},
		{"conditional update in autocommit", []string{readUsed, writeUsed + " AND used = false"}, nil},
		{"checked again with a lock in the second transaction", []string{readUsed, "BEGIN", readUsed + " FOR UPDATE", writeUsed, "COMMIT"}, nil},
		{"check of a set in autocommit", []string{countShift, leave}, []Type{ScopeBug}},

		// Write skew.
		{"check of a set, then a write into it", []string{"BEGIN", countShift, leave, "COMMIT"}, []Type{WriteSkew}},
		{"repeatable read allows write skew", []string{"BEGIN ISOLATION LEVEL REPEATABLE READ", countShift, leave, "COMMIT"}, []Type{WriteSkew}},
		{"serializable prevents write skew", []string{"BEGIN ISOLATION LEVEL SERIALIZABLE", countShift, leave, "COMMIT"}, nil},
		{"locking the set", []string{"BEGIN", "SELECT id FROM doctors WHERE shift = 1 AND on_call FOR UPDATE", leave, "COMMIT"}, nil},
		{"write of a column the check does not use", []string{"BEGIN", "SELECT count(*) FROM doctors WHERE shift = 1 -> count=2", leave, "COMMIT"}, nil},

		// Insert race.
		{"not found, then insert", []string{"BEGIN", findName, addName, "COMMIT"}, []Type{InsertRace}},
		{"insert race in autocommit", []string{findName, addName}, []Type{InsertRace}},
		{"count is zero, then insert", []string{"SELECT count(*) FROM users WHERE name = 'bo' -> count=0", addName}, []Type{InsertRace}},
		{"found, then insert of something else", []string{"SELECT id FROM users WHERE name = 'bo' -> id=1", addName}, nil},
		{"insert of another value", []string{findName, "INSERT INTO users (name) VALUES ('al')"}, nil},
		{"serializable prevents the insert race", []string{"BEGIN ISOLATION LEVEL SERIALIZABLE", findName, addName, "COMMIT"}, nil},
		{"covered by a unique index", []string{"SELECT id FROM members WHERE org = 1 AND name = 'bo' -> none",
			"INSERT INTO members (org, name) VALUES (1, 'bo')"}, nil},
		{"unique index needs more columns than the check", []string{"SELECT id FROM members WHERE name = 'bo' -> none",
			"INSERT INTO members (org, name) VALUES (1, 'bo')"}, []Type{InsertRace}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []Type
			for _, f := range run(schema, request(1, "/x", tt.steps...)).Findings {
				got = append(got, f.Type)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriteSkewBetweenTwoEndpoints(t *testing.T) {
	// Each reads what the other one writes.
	raise := request(1, "/raise", "BEGIN", "SELECT discount FROM coupons WHERE id = 1", "UPDATE limits SET max = 9 WHERE id = 1", "COMMIT")
	spend := request(2, "/spend", "BEGIN", "SELECT max FROM limits WHERE id = 1", "UPDATE coupons SET discount = 5 WHERE id = 1", "COMMIT")
	if got := run(schema, raise).Findings; len(got) != 0 {
		t.Errorf("one endpoint alone: got %+v", got)
	}
	got := run(schema, raise, spend).Findings
	if len(got) != 2 || got[0].Type != WriteSkew || got[1].Type != WriteSkew ||
		!reflect.DeepEqual(got[0].RacesWith, []string{got[1].Endpoint}) {
		t.Errorf("got %+v, want one write skew per endpoint", got)
	}
}

// Recordings hold thousands of requests of the same kind. Comparing them must
// not collect every pair.
func TestWriteSkewCandidatesAreNotMultiplied(t *testing.T) {
	var requests [][]trace.Record
	for n := range 40 {
		requests = append(requests,
			request(2*n+1, "/raise", "BEGIN", "SELECT discount FROM coupons WHERE id = 1", "UPDATE limits SET max = 9 WHERE id = 1", "COMMIT"),
			request(2*n+2, "/spend", "BEGIN", "SELECT max FROM limits WHERE id = 1", "UPDATE coupons SET discount = 5 WHERE id = 1", "COMMIT"))
	}
	a := &analyzer{schema: schema, traces: trace.Build(slices.Concat(requests...)).Traces, updated: map[string]bool{}}
	for i := range a.traces {
		a.inspect(&a.traces[i])
	}
	a.matchCrossings()
	if len(a.hazards) != len(requests) {
		t.Errorf("%d requests gave %d hazards, want one each", len(requests), len(a.hazards))
	}
	for _, f := range run(schema, requests...).Findings {
		if f.Requests != 40 {
			t.Errorf("%s: seen in %d requests, want 40", f.Endpoint, f.Requests)
		}
	}
}

func TestRacesWithEveryEndpointThatWrites(t *testing.T) {
	redeem := request(1, "/redeem", "BEGIN", "SELECT used FROM coupons WHERE code = 'A'", "UPDATE coupons SET used = true WHERE code = 'A'", "COMMIT")
	reset := request(2, "/reset", "UPDATE coupons SET used = false WHERE code = 'B'")
	purge := request(3, "/purge", "DELETE FROM coupons WHERE code = 'B'")
	price := request(4, "/price", "UPDATE coupons SET discount = 1 WHERE code = 'B'")
	got := run(schema, redeem, reset, purge, price).Findings
	if len(got) != 1 || !reflect.DeepEqual(got[0].RacesWith, []string{"/redeem", "/purge", "/reset"}) {
		t.Errorf("got %+v", got)
	}
}

func TestFindingDetails(t *testing.T) {
	steps := []string{"BEGIN", "SELECT used FROM coupons WHERE code = 'A'", "SELECT used FROM coupons WHERE code = 'B'",
		"UPDATE coupons SET used = true WHERE code = 'A'", "UPDATE coupons SET used = true WHERE code = 'B'", "COMMIT"}
	r := run(schema, request(1, "/x", steps...), request(2, "/x", steps...))
	if len(r.Findings) != 1 {
		t.Fatalf("the same pattern must be reported once, got %d findings", len(r.Findings))
	}
	f := r.Findings[0]
	if f.ReadOccurrence != 2 {
		t.Errorf("ReadOccurrence = %d, want 2: a pause after the last read catches both writes", f.ReadOccurrence)
	}
	if f.Requests != 2 || f.Table != "coupons" || !reflect.DeepEqual(f.Columns, []string{"used"}) || f.Confidence != High || f.Status != Potential {
		t.Errorf("got %+v", f)
	}
	if strings.Contains(f.ReadSQL, "/*") || !strings.Contains(f.Fix, "used") || len(f.Steps) == 0 {
		t.Errorf("got read %q, fix %q, %d steps", f.ReadSQL, f.Fix, len(f.Steps))
	}
	again := run(schema, request(5, "/x", strings.Split(strings.ReplaceAll(strings.Join(steps, ";"), "'A'", "'C'"), ";")...))
	if again.Findings[0].ID != f.ID {
		t.Errorf("IDs differ between runs: %s and %s", f.ID, again.Findings[0].ID)
	}
}

func TestConfidence(t *testing.T) {
	star := run(schema, request(1, "/x", "BEGIN", "SELECT * FROM coupons WHERE id = 1", "UPDATE coupons SET used = true WHERE id = 1", "COMMIT"))
	if f := star.Findings[0]; f.Confidence != Medium {
		t.Errorf("SELECT *: confidence %s, want medium, since the app may ignore the column", f.Confidence)
	}
	records := request(1, "/x", "SELECT used FROM coupons WHERE id = 1", "UPDATE coupons SET used = true WHERE id = 1")
	for i := range records {
		records[i].SQL, _, _ = strings.Cut(records[i].SQL, " /*")
	}
	if f := run(schema, records).Findings[0]; f.Confidence != Low {
		t.Errorf("untagged: confidence %s, want low", f.Confidence)
	}
}

func TestWithoutASchemaEqualKeysStillMatch(t *testing.T) {
	got := run(nil, request(1, "/x", "BEGIN", "SELECT used FROM coupons WHERE code = 'A'", "UPDATE coupons SET used = true WHERE code = 'A'", "COMMIT"))
	if len(got.Findings) != 1 || got.Findings[0].Type != LostUpdate {
		t.Errorf("got %+v", got.Findings)
	}
}

func TestRanking(t *testing.T) {
	findings := []Finding{
		{ID: "1", Type: WriteSkew, Status: Potential, EndpointRequests: 9},
		{ID: "2", Type: LostUpdate, Status: Safe, EndpointRequests: 9},
		{ID: "3", Type: LostUpdate, Status: Potential, EndpointRequests: 1},
		{ID: "4", Type: LostUpdate, Status: Potential, EndpointRequests: 5},
		{ID: "5", Type: InsertRace, Status: Confirmed},
		{ID: "6", Type: LostUpdate, Status: Potential, Confidence: Low, EndpointRequests: 99},
	}
	for i := range findings {
		findings[i].Confidence = cmp.Or(findings[i].Confidence, High)
	}
	Rank(findings)
	var order string
	for _, f := range findings {
		order += f.ID
	}
	if order != "543162" {
		t.Errorf("order = %s, want 543162", order)
	}
}

// Some other endpoint renaming coupons does not turn WHERE code = ... into a
// second check of what was read.
func TestKeyColumnIsNoGuardEvenIfItChanges(t *testing.T) {
	redeem := request(1, "/redeem", "BEGIN", "SELECT used FROM coupons WHERE code = 'A'", "UPDATE coupons SET used = true WHERE code = 'A'", "COMMIT")
	rename := request(2, "/rename", "UPDATE coupons SET code = 'Z' WHERE id = 9")
	if got := run(schema, redeem, rename).Findings; len(got) != 1 {
		t.Errorf("got %d findings, want 1", len(got))
	}
}

func TestDropBelow(t *testing.T) {
	r := Report{Findings: []Finding{{ID: "1", Confidence: High}, {ID: "2", Confidence: Medium}, {ID: "3", Confidence: Low}}}
	if err := r.DropBelow(Medium); err != nil || len(r.Findings) != 2 || r.Hidden != 1 {
		t.Errorf("got %+v, %v", r, err)
	}
	if err := r.DropBelow("hgih"); err == nil {
		t.Error("accepted an unknown level")
	}
}

// The check is about more than the plain conditions show, so an index on just
// those would be wrong advice.
func TestInsertRaceWithAConditionThatIsNotAnEquality(t *testing.T) {
	got := run(schema, request(1, "/x", "SELECT id FROM members WHERE org = 1 AND lower(name) = 'bo' -> none",
		"INSERT INTO members (org, name) VALUES (1, 'Bo')")).Findings
	if len(got) != 1 || !reflect.DeepEqual(got[0].Columns, []string{"name", "org"}) || got[0].Confidence != Medium {
		t.Fatalf("got %+v", got)
	}
	if strings.Contains(got[0].Fix, "ON members (org)") || !strings.Contains(got[0].Fix, "expression") {
		t.Errorf("fix: %s", got[0].Fix)
	}
}

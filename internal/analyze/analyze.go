package analyze

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/catalog"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/sqlparse"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

// hazard is a read and a later write of one request with a gap in between that
// nothing protects.
type hazard struct {
	typ         Type
	trace       *trace.Trace
	read, write *trace.Access
	columns     []string // what the decision is based on and the write changes
	predicate   bool     // the read covers a set of rows, not one
	inexact     bool     // an insert race whose check uses more than col = value
	partner     *hazard  // the other request of a write skew between two tables
}

type analyzer struct {
	schema catalog.Schema
	traces []trace.Trace
	// updated holds every table.column that some UPDATE changes.
	updated map[string]bool
	// crossings are candidates for write skew between tables or rows. They are
	// races only if another request reads and writes the other way round.
	crossings []hazard
	hazards   []hazard
}

// Analyze looks for race patterns. schema may be nil, which makes it harder to
// tell that two statements hit the same row and that an index prevents
// duplicates.
func Analyze(input trace.Result, schema catalog.Schema) Report {
	a := &analyzer{schema: schema, traces: input.Traces, updated: map[string]bool{}}
	for _, t := range a.traces {
		for _, acc := range t.Accesses {
			if acc.Kind == sqlparse.Update {
				for _, c := range acc.Write {
					a.updated[acc.Table+"."+c] = true
				}
			}
		}
	}
	for i := range a.traces {
		a.inspect(&a.traces[i])
	}
	a.matchCrossings()
	return a.report(input.Coverage)
}

func (a *analyzer) inspect(t *trace.Trace) {
	for w := range t.Accesses {
		write := &t.Accesses[w]
		switch write.Kind {
		case sqlparse.Insert:
			a.inspectInsert(t, w)
		case sqlparse.Update:
			if !a.inspectSameRow(t, w) && !a.inspectSet(t, w) {
				a.collectCrossings(t, w)
			}
		case sqlparse.Delete:
			// Two requests deleting the same row do no harm, so only a check
			// of a set ("is this the last admin?") matters here.
			a.inspectSet(t, w)
		}
	}
}

// inspectSameRow handles lost updates and scope bugs on a single row. It
// returns true if an earlier read of the row settles the question either way.
// Only the latest one counts: reading again with a lock repairs an earlier
// unprotected read.
func (a *analyzer) inspectSameRow(t *trace.Trace, w int) bool {
	write := &t.Accesses[w]
	for r := w - 1; r >= 0; r-- {
		read := &t.Accesses[r]
		if read.Kind != sqlparse.Select || read.NotFound || !a.sameRow(read, write) {
			continue
		}
		columns := conflict(read, write)
		if len(columns) == 0 {
			continue
		}
		if a.isGuarded(read, write) {
			return true
		}
		h := hazard{typ: LostUpdate, trace: t, read: read, write: write, columns: columns}
		if read.Txn != write.Txn {
			h.typ = ScopeBug
		} else if locksRows(read) || isolationAtLeast(read, "repeatable read") || a.wroteBefore(t, r, write) {
			return true
		}
		a.hazards = append(a.hazards, h)
		return true
	}
	return false
}

// inspectSet handles decisions based on a set of rows, such as a count, when
// the request then changes a row in a way that could change the set.
func (a *analyzer) inspectSet(t *trace.Trace, w int) bool {
	write := &t.Accesses[w]
	for r := w - 1; r >= 0; r-- {
		read := &t.Accesses[r]
		if read.Kind != sqlparse.Select || read.NotFound || read.Table != write.Table || a.isSingleRow(read) {
			continue
		}
		columns := conflict(read, write)
		if len(columns) == 0 {
			continue
		}
		if a.isGuarded(read, write) {
			return true
		}
		h := hazard{typ: WriteSkew, trace: t, read: read, write: write, columns: columns, predicate: true}
		if read.Txn != write.Txn {
			h.typ = ScopeBug
		} else if locksRows(read) || isolationAtLeast(read, "serializable") {
			return true
		}
		a.hazards = append(a.hazards, h)
		return true
	}
	return false
}

// inspectInsert looks for "not found, so insert it".
func (a *analyzer) inspectInsert(t *trace.Trace, w int) {
	insert := &t.Accesses[w]
	for r := w - 1; r >= 0; r-- {
		read := &t.Accesses[r]
		if read.Kind != sqlparse.Select || !read.NotFound || read.Table != insert.Table {
			continue
		}
		checked := checkedColumns(read, insert)
		if len(checked) == 0 {
			continue
		}
		sameTxn := read.Txn == insert.Txn
		if a.hasUniqueWithin(insert.Table, checked) || sameTxn && isolationAtLeast(read, "serializable") {
			return
		}
		a.hazards = append(a.hazards, hazard{typ: InsertRace, trace: t, read: read, write: insert,
			columns: read.Where, inexact: len(checked) < len(read.Where)})
		return
	}
}

// collectCrossings remembers reads of one row followed by a write of another.
// Reads of whole rows are skipped: frameworks do that all the time, for
// example to load the current user.
func (a *analyzer) collectCrossings(t *trace.Trace, w int) {
	write := &t.Accesses[w]
	for r := range w {
		read := &t.Accesses[r]
		if read.Kind != sqlparse.Select || read.NotFound || read.Txn != write.Txn || !a.isSingleRow(read) ||
			slices.Contains(read.Read, sqlparse.Star) || locksRows(read) || isolationAtLeast(read, "serializable") {
			continue
		}
		if read.Table == write.Table && !a.readsRow(t, w) {
			continue
		}
		a.crossings = append(a.crossings, hazard{typ: WriteSkew, trace: t, read: read, write: write, columns: read.Read})
	}
}

// readsRow reports whether the request read the row it writes at w before.
func (a *analyzer) readsRow(t *trace.Trace, w int) bool {
	return slices.ContainsFunc(t.Accesses[:w], func(read trace.Access) bool {
		return read.Kind == sqlparse.Select && a.sameRow(&read, &t.Accesses[w])
	})
}

// matchCrossings compares every candidate with one example of each kind, since
// requests that run the same statements only differ in their values.
func (a *analyzer) matchCrossings() {
	var kinds []*hazard
	seen := map[string]bool{}
	for i := range a.crossings {
		h := &a.crossings[i]
		if id := h.id(); !seen[id] {
			seen[id] = true
			kinds = append(kinds, h)
		}
	}
	for _, h := range a.crossings {
		for _, other := range kinds {
			if other.read.Table != h.write.Table || other.write.Table != h.read.Table {
				continue
			}
			columns := conflict(h.read, other.write)
			if len(columns) > 0 && len(conflict(other.read, h.write)) > 0 {
				h.columns, h.partner = columns, other
				a.hazards = append(a.hazards, h)
			}
		}
	}
}

// conflict returns the columns that read depends on and write replaces. New
// values that the statement computes from the current ones can't be stale.
func conflict(read, write *trace.Access) []string {
	var columns []string
	for _, c := range write.Write {
		if slices.Contains(write.Atomic, c) {
			continue
		}
		if c == sqlparse.Star {
			if slices.Contains(read.Read, sqlparse.Star) {
				return []string{sqlparse.Star}
			}
			return read.Read
		}
		if slices.Contains(read.Read, c) || slices.Contains(read.Read, sqlparse.Star) {
			columns = append(columns, c)
		}
	}
	return columns
}

// isGuarded reports whether write checks again what read saw, as in
// UPDATE ... WHERE used = false. A condition only counts as a guard if its
// column is one that changes; "AND tenant_id = 5" protects nothing.
func (a *analyzer) isGuarded(read, write *trace.Access) bool {
	key := a.rowKey(write)
	for _, c := range write.Where {
		seen := slices.Contains(read.Read, c) || slices.Contains(read.Read, sqlparse.Star)
		changes := slices.Contains(write.Write, c) || a.updated[write.Table+"."+c]
		if seen && changes && !slices.Contains(key, c) {
			return true
		}
	}
	return false
}

// wroteBefore reports whether the transaction changed or inserted the row
// before read r. It then holds the row lock, or nobody else sees the row yet,
// so the read can't be outdated. A statement that affected no row, such as an
// INSERT ... ON CONFLICT DO NOTHING of an existing one, holds no lock.
func (a *analyzer) wroteBefore(t *trace.Trace, r int, write *trace.Access) bool {
	return slices.ContainsFunc(t.Accesses[:r], func(earlier trace.Access) bool {
		if earlier.Txn != write.Txn || earlier.Table != write.Table || earlier.Rows == 0 {
			return false
		}
		if earlier.Kind == sqlparse.Insert {
			return slices.ContainsFunc(earlier.Inserted, func(row map[string]string) bool {
				return a.sameKey(write.Table, row, write.Keys)
			})
		}
		return earlier.Kind == sqlparse.Update && len(earlier.Keys) > 0 && maps.Equal(earlier.Keys, write.Keys)
	})
}

// locksRows reports whether a read keeps others from changing what it saw. Two
// FOR SHARE readers that both go on to write deadlock, so one of them fails.
func locksRows(read *trace.Access) bool { return read.Lock != "" && read.Lock != "key share" }

func isolationAtLeast(a *trace.Access, level string) bool {
	return a.Isolation == "serializable" || a.Isolation == level
}

// sameRow reports whether read returned the row that write changes. That holds
// if both pin a unique key to the same values, or use the same conditions.
func (a *analyzer) sameRow(read, write *trace.Access) bool {
	if read.Table != write.Table || len(write.Keys) == 0 {
		return false
	}
	if len(read.Keys) > 0 && maps.Equal(read.Keys, write.Keys) {
		return true
	}
	known := read.Row // includes the keys, plus what the query returned
	if known == nil {
		known = read.Keys
	}
	return a.sameKey(read.Table, known, write.Keys)
}

// sameKey reports whether both sets of values hold the same unique key.
func (a *analyzer) sameKey(table string, x, y map[string]string) bool {
	return slices.ContainsFunc(a.schema.UniqueKeys(table), func(key []string) bool {
		return hasAll(x, key) && hasAll(y, key) && !slices.ContainsFunc(key, func(c string) bool { return x[c] != y[c] })
	})
}

// isSingleRow reports whether the conditions of acc can match one row at most.
func (a *analyzer) isSingleRow(acc *trace.Access) bool { return a.rowKey(acc) != nil }

// rowKey returns the unique key that the conditions of acc pin down.
func (a *analyzer) rowKey(acc *trace.Access) []string {
	for _, key := range a.schema.UniqueKeys(acc.Table) {
		// The statement's own keys count even if a value could not be decoded.
		if !slices.ContainsFunc(key, func(c string) bool { _, ok := acc.Statement.Keys[c]; return !ok }) {
			return key
		}
	}
	return nil
}

func hasAll(values map[string]string, columns []string) bool {
	return !slices.ContainsFunc(columns, func(c string) bool { _, ok := values[c]; return !ok })
}

// checkedColumns returns the columns for which the insert uses the very value
// that the read did not find, or nothing if any value differs.
func checkedColumns(read, insert *trace.Access) []string {
	for _, row := range insert.Inserted {
		var columns []string
		for c, v := range read.Keys {
			inserted, ok := row[c]
			if !ok {
				continue // filled by a default, or not decoded
			}
			if inserted != v {
				columns = nil
				break
			}
			columns = append(columns, c)
		}
		if len(columns) > 0 {
			slices.Sort(columns)
			return columns
		}
	}
	return nil
}

// hasUniqueWithin reports whether a unique index makes a second row with the
// same values in these columns impossible.
func (a *analyzer) hasUniqueWithin(table string, columns []string) bool {
	return slices.ContainsFunc(a.schema.UniqueKeys(table), func(key []string) bool {
		return !slices.ContainsFunc(key, func(c string) bool { return !slices.Contains(columns, c) })
	})
}

func (a *analyzer) report(coverage trace.Coverage) Report {
	requests := map[string]int{}
	for _, t := range a.traces {
		requests[t.Endpoint]++
	}
	r := Report{Requests: len(a.traces), Coverage: coverage, HasSchema: a.schema != nil, Findings: []Finding{}}
	for _, name := range slices.Sorted(maps.Keys(requests)) {
		r.Endpoints = append(r.Endpoints, Endpoint{Name: name, Requests: requests[name]})
	}

	byID := map[string]*Finding{}
	lastTrace := map[string]*trace.Trace{}
	for _, h := range a.hazards {
		id := h.id()
		f := byID[id]
		if f == nil {
			f = a.newFinding(id, h)
			f.EndpointRequests = requests[f.Endpoint]
			byID[id] = f
		}
		if lastTrace[id] != h.trace {
			lastTrace[id] = h.trace
			f.Requests++
		}
		if h.partner != nil && !slices.Contains(f.RacesWith, h.partner.trace.Endpoint) {
			f.RacesWith = append(f.RacesWith, h.partner.trace.Endpoint)
		}
		if f.Requests == 1 {
			// A request may run the same read for several rows. Pausing after
			// the last one leaves all of them outdated.
			f.ReadOccurrence = max(f.ReadOccurrence, h.readOccurrence())
		}
	}
	for _, f := range byID {
		r.Findings = append(r.Findings, *f)
	}
	Rank(r.Findings)
	return r
}

func (h hazard) id() string {
	sum := sha256.Sum256([]byte(strings.Join(
		[]string{h.trace.Endpoint, h.read.Fingerprint, h.write.Fingerprint}, "\x00")))
	return fmt.Sprintf("%s-%x", strings.ReplaceAll(string(h.typ), "_", "-"), sum[:4])
}

// readOccurrence counts how often the request ran the read, up to and
// including the one that matters.
func (h hazard) readOccurrence() int {
	n := 0
	for i := range h.trace.Accesses {
		acc := &h.trace.Accesses[i]
		if acc.Fingerprint == h.read.Fingerprint {
			n++
		}
		if acc == h.read {
			break
		}
	}
	return n
}

func (a *analyzer) newFinding(id string, h hazard) *Finding {
	f := &Finding{
		ID: id, Type: h.typ, Status: Potential, Confidence: confidence(h),
		Endpoint: h.trace.Endpoint, Table: h.read.Table, Columns: h.columns,
		ReadSQL: h.read.SQL, WriteSQL: h.write.SQL, ReadFingerprint: h.read.Fingerprint,
		Steps: steps(h), Fix: fix(h),
	}
	if h.partner == nil {
		f.RacesWith = a.writersOf(h)
	}
	return f
}

// writersOf lists the endpoints that can invalidate the read: the endpoint
// itself first, then all others that write the same columns.
func (a *analyzer) writersOf(h hazard) []string {
	others := map[string]bool{}
	for _, t := range a.traces {
		for i := range t.Accesses {
			acc := &t.Accesses[i]
			if acc.Table != h.read.Table {
				continue
			}
			changes := acc.Kind == sqlparse.Delete || acc.Kind == sqlparse.Update && overlap(h.read.Read, acc.Write)
			if h.typ == InsertRace {
				changes = acc.Kind == sqlparse.Insert
			}
			if changes {
				others[t.Endpoint] = true
			}
		}
	}
	delete(others, h.trace.Endpoint)
	return append([]string{h.trace.Endpoint}, slices.Sorted(maps.Keys(others))...)
}

func overlap(read, written []string) bool {
	return slices.Contains(read, sqlparse.Star) ||
		slices.ContainsFunc(written, func(c string) bool { return slices.Contains(read, c) })
}

// confidence is lower when the app may not have used what it read, when it is
// not certain that the rows are related, or when requests were guessed.
func confidence(h hazard) Confidence {
	doubts := 0
	if slices.Contains(h.read.Read, sqlparse.Star) {
		doubts++
	}
	if h.predicate || h.inexact || h.partner != nil {
		doubts++
	}
	if !h.trace.Tagged {
		doubts += 2
	}
	return []Confidence{High, Medium, Low, Low, Low}[doubts]
}

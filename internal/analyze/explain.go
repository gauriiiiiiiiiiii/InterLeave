package analyze

import (
	"fmt"
	"strings"
)

// steps tells the story of the race in the same order that confirm mode
// forces: A reads, B runs from start to end, A continues.
func steps(h hazard) []Step {
	otherRead, otherWrite := h.read.SQL, h.write.SQL
	if h.partner != nil {
		otherRead, otherWrite = h.partner.read.SQL, h.partner.write.SQL
	}
	var seenA, seenB, last string
	switch h.typ {
	case LostUpdate:
		seenA, seenB = "A decides based on this value", "B sees the same value"
		last = "A overwrites B's change without noticing it"
	case ScopeBug:
		seenA, seenB = "this transaction ends here, and any lock ends with it", "B sees the same state"
		last = "a new transaction, based on what A saw before B's change"
	case InsertRace:
		seenA, seenB = "A finds nothing", "B finds nothing either"
		last = "now there are two rows"
	case WriteSkew:
		seenA, seenB = "A checks the rule, and it holds", "B checks it too, and it still holds"
		last = "each write is fine on its own, but together they break the rule"
	}
	return []Step{
		{"A", h.read.SQL, seenA},
		{"B", otherRead, seenB},
		{"B", otherWrite, "B finishes and commits"},
		{"A", h.write.SQL, last},
	}
}

func fix(h hazard) string {
	table, columns := h.read.Table, strings.Join(h.columns, ", ")
	switch h.typ {
	case LostUpdate:
		return fmt.Sprintf("Add FOR UPDATE to the SELECT on %s, so that a second request waits for the first. "+
			"Or check again while writing: add AND %s = <the value you read> to the WHERE clause of the UPDATE, and treat 0 affected rows as a conflict. "+
			"If the new value is computed from the old one, let the database do it: SET n = n - 1 WHERE n > 0.", table, h.columns[0])
	case ScopeBug:
		return fmt.Sprintf("Run the SELECT and the write on %s in one transaction and add FOR UPDATE to the SELECT. "+
			"A lock taken in autocommit, or in an earlier transaction, is already gone when the write runs.", table)
	case InsertRace:
		if h.inexact {
			return fmt.Sprintf("Create a unique index on %s that matches the check. The check is not a plain comparison of %s, "+
				"so the index may need an expression, as in (lower(name)), or a WHERE clause. "+
				"Then handle error 23505 (unique_violation).", table, columns)
		}
		return fmt.Sprintf("Create a unique index: CREATE UNIQUE INDEX ON %s (%s). "+
			"Then use INSERT ... ON CONFLICT DO NOTHING, or handle error 23505 (unique_violation).", table, columns)
	case WriteSkew:
		return "Run the transaction with ISOLATION LEVEL SERIALIZABLE and retry it on error 40001. " +
			"Or lock every row that the check reads with SELECT ... FOR UPDATE before deciding."
	}
	return ""
}

package planner

import (
	"slices"

	"github.com/block/pg-sprite/pkg/statement"
)

// inlineCheckSequence is the safer sequence for a single ADD COLUMN whose
// inline constraints are plain CHECKs: one statement that adds the column
// without them and each check NOT VALID, then each check validated online
// (statement.SplitInlineChecks). The first step runs under the ADD COLUMN's
// ACCESS EXCLUSIVE lock and its column must be the metadata-only or
// fast-default add, so the column without its checks is classified again;
// a column that would not add online gets no sequence. An unnamed check
// takes the name the server would give it on this table, from the live
// columns and the names the schema already uses.
//
// The first step commits the column and its checks together or not at all,
// so a check the server cannot add leaves no column behind. A failed
// VALIDATE, such as a row the check rejects, leaves the column and the
// NOT VALID check, which enforces every new write, and a rerun of that
// VALIDATE step finishes it. No step is catalog-only: the first step parses
// each check's expression under the lock, which the expression proof does
// not cover for an inline check.
//
// Nil for an inline UNIQUE, PRIMARY KEY, or FOREIGN KEY, which need an
// index build or another table's lock; for a CHECK marked NO INHERIT; and
// for any other shape SplitInlineChecks refuses.
func inlineCheckSequence(op statement.Op, st statement.Statement, sql string, facts Facts) []string {
	if !onlyChecks(op.InlineConstraints) {
		return nil
	}
	bare := op
	bare.InlineConstraints = nil
	if !addsColumnOnline(classifyOp(bare, st, facts, sql, true)) {
		return nil
	}
	split, err := statement.SplitInlineChecks(sql, constraintNaming(facts))
	if err != nil {
		return nil
	}
	return slices.Concat([]string{split.AddColumnAndChecks}, split.Validate)
}

// onlyChecks reports whether every inline constraint is a CHECK.
func onlyChecks(kinds []statement.ConstraintKind) bool {
	return len(kinds) > 0 && !slices.ContainsFunc(kinds, func(k statement.ConstraintKind) bool {
		return k != statement.ConstraintCheck
	})
}

// addsColumnOnline reports whether a column add was routed as the
// metadata-only or fast-default add that runs natively as written.
func addsColumnOnline(d Decision) bool {
	if d.Route != RouteNative {
		return false
	}
	return d.Reason == ReasonMetadataOnly || d.Reason == ReasonFastDefault
}

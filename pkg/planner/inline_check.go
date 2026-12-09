package planner

import (
	"slices"

	"github.com/block/pg-sprite/pkg/statement"
)

// inlineCheckSequence is the safer sequence for a single ADD COLUMN whose
// inline constraints are plain CHECKs: the column added without them, then
// each check added NOT VALID, then each validated online
// (statement.SplitInlineChecks). The column step runs under the ADD
// COLUMN's ACCESS EXCLUSIVE lock and must itself be the metadata-only or
// fast-default add, so the column without its checks is classified again;
// a column that would not add online gets no sequence. An unnamed check
// takes the name the server would give it on this table, from the live
// columns and the names the schema already uses.
//
// The steps commit one at a time. A failed NOT VALID step leaves the column
// added without that check; a failed VALIDATE, such as a row the check
// rejects, leaves the column and the NOT VALID check, which enforces every
// new write, and a rerun of that VALIDATE step finishes it. CatalogOnlySteps
// lists the column step when the server proved it adds on the catalog
// alone; a check's NOT VALID step parses the check's expression under the
// lock, which the expression proof does not cover for an inline check, so it
// is not listed.
//
// Nil for an inline UNIQUE, PRIMARY KEY, or FOREIGN KEY, which need an
// index build or another table's lock; for a CHECK marked NO INHERIT; and
// for any other shape SplitInlineChecks refuses.
func inlineCheckSequence(op statement.Op, st statement.Statement, sql string, facts Facts) (steps, catalogOnly []string) {
	if !onlyChecks(op.InlineConstraints) {
		return nil, nil
	}
	bare := op
	bare.InlineConstraints = nil
	column := classifyOp(bare, st, facts, sql, true)
	if !addsColumnOnline(column) {
		return nil, nil
	}
	split, err := statement.SplitInlineChecks(sql, constraintNaming(facts))
	if err != nil {
		return nil, nil
	}
	steps = slices.Concat([]string{split.AddColumn}, split.AddNotValid, split.Validate)
	if column.ProvenCatalogOnly {
		catalogOnly = []string{split.AddColumn}
	}
	return steps, catalogOnly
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

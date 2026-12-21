package plan

import (
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// RefuseUndeclarableForeignKeyDrops marks as refused every statement that
// drops one of the named foreign keys: a live key a desired file cannot
// declare, such as one into another schema, so the diff plans its drop
// whatever the file says. Running it would remove a key the file's author had no way to keep.
// Every other foreign-key drop keeps its route and runs as a destructive,
// checked DROP CONSTRAINT. The rest of the plan keeps its routing; admission
// is all-or-nothing, so one refused statement keeps the whole plan from
// running.
func RefuseUndeclarableForeignKeyDrops(report *Report, undeclarable map[string]bool) {
	refuseForeignKeyDrops(report, undeclarable, UndeclarableForeignKeyRefusal())
}

// RefuseColumnFirstForeignKeyDrops marks as refused every statement that
// drops one of the named foreign keys: a live key a plan that changes its
// columns first drops ahead of the foreign key it adds or validates. Between
// the two statements writes are checked against no key. A new name for the
// key does not close that gap; applying the column change on its own first
// does. It runs before RefuseChangedForeignKeyDrops, so a key both name keeps
// this cause: the column change has to land first either way.
func RefuseColumnFirstForeignKeyDrops(report *Report, keys map[string]bool) {
	refuseForeignKeyDrops(report, keys, ColumnFirstForeignKeyRefusal())
}

// RefuseChangedForeignKeyDrops marks as refused every statement that drops
// one of the named foreign keys: a live key the plan drops before the
// foreign key that replaces it is added, such as one the desired file
// changes under the same name on a partitioned table, which cannot take the
// in-place replacement. Between the two statements writes are checked
// against no key, so rows the new key forbids could get in. Declaring the
// changed key under a new name adds it before the old one is dropped.
func RefuseChangedForeignKeyDrops(report *Report, changed map[string]bool) {
	refuseForeignKeyDrops(report, changed, ChangedForeignKeyRefusal())
}

// refuseForeignKeyDrops refuses each statement that drops one of the named
// foreign keys with refusal, a declarative-foreign-key refusal whose cause
// says which kind of drop it is.
func refuseForeignKeyDrops(report *Report, keys map[string]bool, refusal verdict.Refusal) {
	refuseStatements(report, func(i int) (verdict.Refusal, executor.CreateShapeCause) {
		st := report.Statements[i]
		if st.Kind != schemadiff.ChangeDropForeignKey || st.Drops == nil || !keys[st.Drops.Name] {
			return verdict.Refusal{}, ""
		}
		return refusal, ""
	})
}

// ForeignKeyRefusal classifies a statement that adds a foreign key in a run
// asked to refuse them. pg-sprite would plan the key online; the project
// chose to keep foreign keys out of its schema, so the class is
// project-rule, and removing the key from the file is the fix. The plan
// keeps the statement, so the diff still shows it.
func ForeignKeyRefusal() verdict.Refusal {
	return verdict.ProjectRule(verdict.ReasonForeignKeyRefused)
}

// RefuseForeignKeyAdds marks as refused every statement that adds a foreign
// key: each ADD FOREIGN KEY, and, when createDeclaresForeignKey is set, the
// CREATE TABLE of a new table whose desired file declares one, since that
// statement creates the key with the table. A foreign key the live table
// already has, kept as it is, plans no statement, so it is never refused,
// and neither is the validation or the drop of one. A key changed under its
// name, or moved to a new one, plans an ADD FOREIGN KEY and is refused. A
// statement already refused keeps its reason, so the caller stamps this
// rule after the refusals pg-sprite makes on its own. The rest of the plan keeps its
// routing; admission is all-or-nothing, so one refused statement keeps the
// whole plan from running.
func RefuseForeignKeyAdds(report *Report, createDeclaresForeignKey bool) {
	refuseStatements(report, func(i int) (verdict.Refusal, executor.CreateShapeCause) {
		switch report.Statements[i].Kind {
		case schemadiff.ChangeAddForeignKey:
			return ForeignKeyRefusal(), ""
		case schemadiff.ChangeCreateTable:
			if createDeclaresForeignKey {
				return ForeignKeyRefusal(), ""
			}
		}
		return verdict.Refusal{}, ""
	})
}

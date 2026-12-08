package schemadiff

import (
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/statement"
)

// A standalone index whose definition changes under the same name is
// replaced, not dropped and rebuilt: the new index is built concurrently
// under a temporary name while the old one keeps serving reads and, for a
// unique index, keeps rejecting duplicates. Only once the new index is valid
// is the old one dropped, and the new one renamed to the old name. A unique
// rule is enforced by one index or the other at every moment, and a failed
// build leaves the old index in place.
//
// Dropping first, the way a removed index goes, would leave the table without
// the index for as long as the build takes, and a concurrent build waits for
// every older transaction in the database. Duplicates could land in that
// window and fail the build, leaving no unique rule at all.
//
// A unique constraint the desired table declares as a standalone index of
// the same name is replaced the same way: the new index is built under the
// temporary name while the constraint keeps enforcing its rule, then the
// constraint is dropped and the new index renamed to its name.

// indexReplacement is how one changed index is replaced.
type indexReplacement struct {
	// live is the index the table has under the desired name, with the
	// old definition. It and constraint are both zero when an earlier run
	// already dropped the old object, after building temp.
	live Index
	// constraint is the unique constraint the table has under the desired
	// name, which the desired table declares as a standalone index instead.
	constraint Constraint
	// want is the desired index.
	want Index
	// temp is the temporary name the new index is built under.
	temp string
	// build is false when a valid index under temp with the desired
	// definition is already on the table: an earlier run built it and
	// stopped before the rename.
	build bool
}

// replacedIndexes names the standalone indexes of a table diff that are
// replaced rather than dropped and rebuilt, keyed by index name: a changed
// index, or a unique constraint the desired table declares as an index of
// its name. A partitioned parent's index is replaced the same way: the
// new definition runs as the partitioned index build under the temporary
// name, each partition's index built concurrently and attached, while the
// old index keeps enforcing; the old index's drop is the one blocking step,
// catalog-only, and runs only once the build is valid. A table whose diff
// changes its columns first (see changesColumnsFirst) keeps the drop and
// rebuild. A diff that only drops columns replaces like any other: the
// column drops run after the replacements.
//
// A replacement an earlier run left part-way is picked up where it stopped:
// a valid temp index with the desired definition is not built again, and
// when the old index is already gone, only the rename is left.
func replacedIndexes(partitioned, columnsFirst bool, schema string, liveCons map[string]Constraint, liveIdx map[string]Index, desired Model, desiredIdx map[string]Index, adopted map[string]struct{}) (map[string]indexReplacement, error) {
	replaced := make(map[string]indexReplacement)
	if columnsFirst {
		return replaced, nil
	}
	desiredCons := constraintsByName(desired.Constraints)
	for _, want := range desired.Indexes {
		temp := replacementIndexName(want.Name)
		had, ok := liveIdx[want.Name]
		con, isConstraint := liveCons[want.Name]
		r := indexReplacement{want: want, temp: temp, build: true}
		switch {
		case ok && isIndexChange(had, want, adopted):
			if err := refuseReferencedIndexDrop(schema, desired.Table, had, true, nil); err != nil {
				return nil, err
			}
			r.live = had
		case !ok && isConstraint && isUniqueConstraint(con):
			r.constraint = con
		case ok && had.Invalid:
			if err := refuseInterruptedReplacementDrop(partitioned, schema, liveIdx, desiredIdx, adopted, had, want, temp); err != nil {
				return nil, err
			}
			continue
		case !ok:
			// want's name is free: only the rename of an earlier
			// replacement may be left.
			resumed, err := isReplacementBuild(liveIdx, desiredIdx, adopted, want, temp)
			if err != nil {
				return nil, err
			}
			if resumed {
				replaced[want.Name] = indexReplacement{want: want, temp: temp}
			}
			continue
		default:
			continue
		}
		if err := refuseTakenReplacementName(want.Name, temp, desiredIdx, desiredCons, liveCons); err != nil {
			return nil, err
		}
		if built, taken := liveIdx[temp]; taken {
			same, err := sameIndexUnderName(built, want)
			if err != nil {
				return nil, err
			}
			switch {
			case !same:
				return nil, replacementIndexHeld(partitioned, schema, want.Name, built)
			case !built.Invalid:
				r.build = false
			}
		}
		replaced[want.Name] = r
	}
	return replaced, nil
}

// isIndexChange reports whether the live index had is a valid index that
// desired keeps under its name with another definition, and that no new key
// constraint takes over. An unfinished build is never replaced: its removal
// belongs to the concurrent build path (see indexNeedsDrop).
func isIndexChange(had, want Index, adopted map[string]struct{}) bool {
	if _, ok := adopted[had.Name]; ok {
		return false
	}
	return !had.Invalid && had.Def != want.Def
}

// isReplacementBuild reports whether the live index under temp is an
// earlier replacement's finished build of want: valid, with want's
// definition, and neither named by the desired table nor taken over by a
// new key constraint. An index a constraint adopts belongs to that
// constraint, so a rename would take it from under the key.
func isReplacementBuild(liveIdx, desiredIdx map[string]Index, adopted map[string]struct{}, want Index, temp string) (bool, error) {
	built, ok := liveIdx[temp]
	if !ok || built.Invalid {
		return false, nil
	}
	if _, named := desiredIdx[temp]; named {
		return false, nil
	}
	if _, taken := adopted[temp]; taken {
		return false, nil
	}
	return sameIndexUnderName(built, want)
}

// refuseInterruptedReplacementDrop refuses a table whose old index is
// invalid while an earlier replacement's finished build of want sits under
// temp. That is what an interrupted DROP INDEX CONCURRENTLY of the old index
// leaves: the server marks the index invalid before it removes it. The build
// under temp is then the only index enforcing the rule, and a plan that
// treated it as an undeclared index would drop it. The plan cannot tell the
// invalid index from a build still running, so the refusal names the
// statement that finishes the drop; the next plan is the rename alone.
//
// A partitioned parent's index has no concurrent drop, and a plain DROP
// INDEX never leaves it invalid. There an invalid old index means a
// partition has no index attached to it, so the refusal says that and names
// the plain DROP INDEX, with no build to wait for.
func refuseInterruptedReplacementDrop(partitioned bool, schema string, liveIdx, desiredIdx map[string]Index, adopted map[string]struct{}, had, want Index, temp string) error {
	built, err := isReplacementBuild(liveIdx, desiredIdx, adopted, want, temp)
	if err != nil || !built {
		return err
	}
	if partitioned {
		return unsupported(CauseReplacementIndexName, "%w: index %q is invalid, so a partition has no index attached to it, and its replacement %q is valid with the desired definition; run %s and plan again, and the plan renames %q",
			ErrUnsupportedChange, had.Name, temp, leftoverIndexDrop(partitioned, schema, had.Name), temp)
	}
	return unsupported(CauseReplacementIndexName, "%w: index %q is invalid, and its replacement %q is valid with the desired definition, so an earlier replacement's drop of %q likely stopped part-way; once pg_stat_progress_create_index shows no backend building %q, run %s and plan again, and the plan renames %q",
		ErrUnsupportedChange, had.Name, temp, had.Name, had.Name, leftoverIndexDrop(partitioned, schema, had.Name), temp)
}

// refuseTakenReplacementName refuses a replacement whose temporary name the
// desired table names, or a live constraint holds. A live index under it is
// handled by the caller, which can tell an earlier run's build from another
// index.
func refuseTakenReplacementName(index, temp string, desiredIdx map[string]Index, desiredCons, liveCons map[string]Constraint) error {
	if _, taken := desiredIdx[temp]; taken {
		return unsupported(CauseReplacementIndexName, "%w: index %q is replaced by building its new definition as %q, which the desired table also names; rename that index",
			ErrUnsupportedChange, index, temp)
	}
	if _, taken := desiredCons[temp]; taken {
		return unsupported(CauseReplacementIndexName, "%w: index %q is replaced by building its new definition as %q, which the desired table also names; rename that constraint",
			ErrUnsupportedChange, index, temp)
	}
	if _, taken := liveCons[temp]; taken {
		return unsupported(CauseReplacementIndexName, "%w: index %q is replaced by building its new definition as %q, which the live table already names; rename that constraint",
			ErrUnsupportedChange, index, temp)
	}
	return nil
}

// replacementIndexHeld refuses a replacement whose temporary name a live
// index with another definition holds. An invalid one is most likely the
// failed build of an earlier attempt at another definition; the refusal
// names the statement that clears it, since no plan can tell an abandoned
// build from one still running. A valid one the desired table does not
// declare is most likely an earlier attempt's build for a definition the file
// no longer asks for; the refusal names the same statement, since the
// replacement must not drop an index it did not build and reuse its name.
// On a partitioned parent the statement is the plain DROP INDEX.
func replacementIndexHeld(partitioned bool, schema, index string, ix Index) error {
	if ix.Invalid {
		// On a partitioned parent the entry is an unfinished partitioned index
		// build the file does not declare, so the file's plan without this
		// change drops it as its proven drop. That drop needs no
		// --accept-blocking but is still destructive: it runs only with
		// --expect-fingerprint and --allow-destructive.
		proven := ""
		if partitioned {
			proven = fmt.Sprintf(", or first run the desired file without this index change, whose plan drops %q as an unfinished partitioned index build's leftover without --accept-blocking, still with --expect-fingerprint and --allow-destructive", ix.Name)
		}
		return unsupported(CauseReplacementIndexName, "%w: index %q is replaced by building its new definition as %q, and an unfinished build of another definition is on the table under that name, likely left by an earlier attempt; once pg_stat_progress_create_index shows no backend building it, run %s and plan again%s",
			ErrUnsupportedChange, index, ix.Name, leftoverIndexDrop(partitioned, schema, ix.Name), proven)
	}
	return unsupported(CauseReplacementIndexName, "%w: index %q is replaced by building its new definition as %q, and a valid index the desired table does not declare already holds that name, likely an earlier attempt's build for another definition; run %s and plan again",
		ErrUnsupportedChange, index, ix.Name, leftoverIndexDrop(partitioned, schema, ix.Name))
}

// leftoverIndexDrop is the statement a refusal names to clear an index an
// earlier replacement left on the table: DROP INDEX CONCURRENTLY, or on a
// partitioned parent, which has no concurrent drop for its index, the plain
// DROP INDEX, which locks the table and every partition while it runs.
func leftoverIndexDrop(partitioned bool, schema, index string) string {
	ref := pgx.Identifier{schema, index}.Sanitize()
	if partitioned {
		return "DROP INDEX " + ref + " when a lock on the table and every partition is acceptable"
	}
	return "DROP INDEX CONCURRENTLY " + ref
}

// sameIndexUnderName reports whether built, read under its own name, has
// want's definition. Both are renamed to want's name and printed by the same
// deparser, so the comparison sees the definition and not the name.
func sameIndexUnderName(built, want Index) (bool, error) {
	got, err := statement.RenameIndex(built.Def, want.Name)
	if err != nil {
		return false, fmt.Errorf("read the definition of index %s: %w", built.Name, err)
	}
	wanted, err := statement.RenameIndex(want.Def, want.Name)
	if err != nil {
		return false, fmt.Errorf("read the definition of index %s: %w", want.Name, err)
	}
	return got == wanted, nil
}

// replaceIndexChanges is the plan that replaces r.live or r.constraint with
// r.want: build the new index under its temporary name, drop the old index
// or constraint, then rename the new index to the old name. Each step a
// resumed replacement has already taken is left out. table is the
// qualified table a constraint is dropped from.
func replaceIndexChanges(schema, table string, r indexReplacement) ([]Change, error) {
	var changes []Change
	def, err := statement.RenameIndex(r.want.Def, r.temp)
	if err != nil {
		return nil, fmt.Errorf("name the replacement of index %s: %w", r.want.Name, err)
	}
	if r.build {
		create, err := statement.Qualify(def, schema)
		if err != nil {
			return nil, fmt.Errorf("qualify the replacement of index %s: %w", r.want.Name, err)
		}
		changes = append(changes, Change{SQL: create, Kind: ChangeCreateIndex})
	}
	switch {
	case r.live.Name != "":
		changes = append(changes, Change{
			SQL:         "DROP INDEX " + pgx.Identifier{schema, r.live.Name}.Sanitize(),
			Kind:        ChangeDropIndex,
			Destructive: true,
			Drops:       &DroppedObject{Kind: DroppedIndex, Name: r.live.Name, Definition: r.live.Def},
			ReplacedBy:  r.temp,
			Replacement: &IndexReplacement{Index: r.temp, Def: def},
		})
	case r.constraint.Name != "":
		changes = append(changes, Change{
			SQL:         "ALTER TABLE " + table + " DROP CONSTRAINT " + pgx.Identifier{r.constraint.Name}.Sanitize(),
			Kind:        dropConstraintKind(r.constraint),
			Destructive: true,
			Drops:       &DroppedObject{Kind: DroppedConstraint, Name: r.constraint.Name, Definition: r.constraint.Def},
			ReplacedBy:  r.temp,
			Replacement: &IndexReplacement{Index: r.temp, Def: def},
		})
	}
	changes = append(changes, Change{
		SQL:     "ALTER INDEX " + pgx.Identifier{schema, r.temp}.Sanitize() + " RENAME TO " + pgx.Identifier{r.want.Name}.Sanitize(),
		Kind:    ChangeRenameIndex,
		Renames: &IndexRename{Index: r.temp, Def: def},
	})
	return changes, nil
}

// refuseReferencedIndexDrop refuses a plan that drops ix while a foreign key
// references it. PostgreSQL refuses that drop, so a plan that carried it
// would build whatever came before it, a replacement index included, and
// then fail the same way on every run. A foreign key on the table itself
// that the plan drops first, named in dropped, no longer depends on ix by
// the time it is dropped. changed says whether the desired table keeps the
// index under another definition rather than removing it.
func refuseReferencedIndexDrop(schema, table string, ix Index, changed bool, dropped map[string]bool) error {
	var ref *IncomingForeignKey
	for i := range ix.ReferencedBy {
		r := &ix.ReferencedBy[i]
		if r.Schema == schema && r.Table == table && dropped[r.Constraint] {
			continue
		}
		ref = r
		break
	}
	if ref == nil {
		return nil
	}
	keep := "keep the index"
	if changed {
		keep = "keep the index's definition"
	}
	return unsupported(CauseReferencedIndex, "%w: index %q is referenced by foreign key %q on table %s, and PostgreSQL does not drop an index a foreign key depends on; drop or change %q first, or %s",
		ErrUnsupportedChange, ix.Name, ref.Constraint, pgx.Identifier{ref.Schema, ref.Table}.Sanitize(), ref.Constraint, keep)
}

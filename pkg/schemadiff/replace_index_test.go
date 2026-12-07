package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

const (
	liveNameIndex  = "CREATE INDEX events_name_idx ON events USING btree (name)"
	wantNameIndex  = "CREATE UNIQUE INDEX events_name_idx ON events USING btree (name)"
	builtNameIndex = "CREATE UNIQUE INDEX events_name_idx_new ON events USING btree (name)"
)

// desiredUniqueName is base() with events_name_idx made unique.
func desiredUniqueName() Model {
	m := base()
	m.Indexes = []Index{{Name: "events_name_idx", Def: wantNameIndex}}
	return m
}

// A changed index is replaced: its new definition is built as
// <name>_new while the old index keeps serving, then the old index is dropped
// and the new one renamed to its name. The drop names its replacement, so a
// consumer can tell it from a drop that removes the index's guarantee.
func TestDiffChangedIndexIsReplaced(t *testing.T) {
	changes, err := Diff("public", base(), desiredUniqueName())
	require.NoError(t, err)
	require.Equal(t, []string{
		`CREATE UNIQUE INDEX events_name_idx_new ON public.events USING btree (name)`,
		`DROP INDEX "public"."events_name_idx"`,
		`ALTER INDEX "public"."events_name_idx_new" RENAME TO "events_name_idx"`,
	}, sqls(changes))
	assert.Equal(t, []ChangeKind{ChangeCreateIndex, ChangeDropIndex, ChangeRenameIndex},
		[]ChangeKind{changes[0].Kind, changes[1].Kind, changes[2].Kind})

	drop := changes[1]
	assert.True(t, drop.Destructive)
	assert.Equal(t, "events_name_idx_new", drop.ReplacedBy)
	assert.Equal(t, &DroppedObject{Kind: DroppedIndex, Name: "events_name_idx", Definition: liveNameIndex}, drop.Drops)
	assert.Equal(t, &IndexReplacement{Index: "events_name_idx_new", Def: builtNameIndex}, drop.Replacement,
		"the drop carries the index it must find in place, as introspection reads it")
	assert.False(t, changes[0].Destructive)
	assert.False(t, changes[2].Destructive)
	assert.Empty(t, changes[0].ReplacedBy)
}

// A run that stopped after building the replacement resumes at the drop: the
// valid build under the temporary name is kept, not dropped as an index the
// desired table does not name, and not built again.
func TestDiffChangedIndexResumesAfterTheBuild(t *testing.T) {
	live := base()
	live.Indexes = append(live.Indexes, Index{Name: "events_name_idx_new", Def: builtNameIndex})

	changes, err := Diff("public", live, desiredUniqueName())
	require.NoError(t, err)
	assert.Equal(t, []string{
		`DROP INDEX "public"."events_name_idx"`,
		`ALTER INDEX "public"."events_name_idx_new" RENAME TO "events_name_idx"`,
	}, sqls(changes))
	assert.Equal(t, "events_name_idx_new", changes[0].ReplacedBy)
	assert.Equal(t, &IndexReplacement{Index: "events_name_idx_new", Def: builtNameIndex}, changes[0].Replacement)
}

// A run that stopped after dropping the old index has only the rename left.
// Planning a fresh build of the desired name, after dropping the build that
// already enforces it, would leave the table without the index again.
func TestDiffChangedIndexResumesAfterTheDrop(t *testing.T) {
	live := base()
	live.Indexes = []Index{{Name: "events_name_idx_new", Def: builtNameIndex}}

	changes, err := Diff("public", live, desiredUniqueName())
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER INDEX "public"."events_name_idx_new" RENAME TO "events_name_idx"`,
	}, sqls(changes))
}

// A failed build of the replacement leaves an invalid index under the
// temporary name. The next plan carries the same build, as it does for any
// unfinished build of the desired definition under the desired name, and
// reports the leftover as one the build meets: the build refuses while the
// leftover holds the name, until it is proven abandoned and dropped. The old
// index stays until the build succeeds.
func TestDiffChangedIndexRebuildsAFailedReplacement(t *testing.T) {
	live := base()
	live.Indexes = append(live.Indexes, Index{Name: "events_name_idx_new", Def: builtNameIndex, Invalid: true})

	changes, err := Diff("public", live, desiredUniqueName())
	require.NoError(t, err)
	assert.Equal(t, []string{
		`CREATE UNIQUE INDEX events_name_idx_new ON public.events USING btree (name)`,
		`DROP INDEX "public"."events_name_idx"`,
		`ALTER INDEX "public"."events_name_idx_new" RENAME TO "events_name_idx"`,
	}, sqls(changes))
	assert.Equal(t, []Advisory{{Kind: AdvisoryInvalidIndexRebuild, Index: "events_name_idx_new"}}, Advisories(live, desiredUniqueName()))
}

// The temporary name is refused when anything else holds it: an index of
// another definition, live or unfinished, or an object the desired or live
// table names. The replacement never drops or reuses an object it did not
// build.
func TestDiffChangedIndexRefusesATakenReplacementName(t *testing.T) {
	tests := []struct {
		name    string
		live    func(*Model)
		desired func(*Model)
		want    string
	}{
		{
			name: "a live index of another definition",
			live: func(m *Model) {
				m.Indexes = append(m.Indexes, Index{Name: "events_name_idx_new", Def: "CREATE INDEX events_name_idx_new ON events USING btree (id)"})
			},
			want: `a valid index the desired table does not declare already holds that name, likely an earlier attempt's build for another definition; run DROP INDEX CONCURRENTLY "public"."events_name_idx_new" and plan again`,
		},
		{
			name: "an unfinished build of another definition",
			live: func(m *Model) {
				m.Indexes = append(m.Indexes, Index{Name: "events_name_idx_new", Def: "CREATE INDEX events_name_idx_new ON events USING btree (id)", Invalid: true})
			},
			want: `run DROP INDEX CONCURRENTLY "public"."events_name_idx_new" and plan again`,
		},
		{
			name: "a desired index",
			desired: func(m *Model) {
				m.Indexes = append(m.Indexes, Index{Name: "events_name_idx_new", Def: "CREATE INDEX events_name_idx_new ON events USING btree (id)"})
			},
			want: "which the desired table also names; rename that index",
		},
		{
			name: "a live constraint",
			live: func(m *Model) {
				m.Constraints = append(m.Constraints, Constraint{Name: "events_name_idx_new", Def: "CHECK ((id > 0))"})
			},
			want: "which the live table already names; rename that constraint",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			live, desired := base(), desiredUniqueName()
			if tt.live != nil {
				tt.live(&live)
			}
			if tt.desired != nil {
				tt.desired(&desired)
			}
			_, err := Diff("public", live, desired)
			require.ErrorIs(t, err, ErrUnsupportedChange)
			var u *UnsupportedChangeError
			require.ErrorAs(t, err, &u)
			assert.Equal(t, CauseReplacementIndexName, u.Cause)
			assert.Contains(t, err.Error(), `index "events_name_idx" is replaced by building its new definition as "events_name_idx_new"`)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, err.Error(), "without --accept-blocking", "only a partitioned parent's refusal names the proven drop")
		})
	}
}

// A table whose diff retypes a column keeps the drop and rebuild: the
// retype rebuilds the index anyway.
func TestDiffChangedIndexKeepsTheDropAndRebuild(t *testing.T) {
	desired := desiredUniqueName()
	desired.Columns[1].Type = "text"
	changes, err := Diff("public", base(), desired)
	require.NoError(t, err)
	assert.Equal(t, `DROP INDEX "public"."events_name_idx"`, changes[0].SQL)
	assert.Empty(t, changes[0].ReplacedBy)
	assert.Equal(t, `CREATE UNIQUE INDEX events_name_idx ON public.events USING btree (name)`, changes[len(changes)-1].SQL)
}

// A partitioned parent's changed unique index is replaced like a plain
// table's: the new definition is built under the temporary name while the
// old index keeps rejecting duplicates, and the old index is dropped only
// after, so the table is never without a unique index on the key.
func TestDiffReplacesAPartitionedParentsChangedIndex(t *testing.T) {
	live, desired := base(), desiredUniqueName()
	live.PartitionKey, desired.PartitionKey = "RANGE (id)", "RANGE (id)"
	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`CREATE UNIQUE INDEX events_name_idx_new ON public.events USING btree (name)`,
		`DROP INDEX "public"."events_name_idx"`,
		`ALTER INDEX "public"."events_name_idx_new" RENAME TO "events_name_idx"`,
	}, sqls(changes))
	assert.Equal(t, "events_name_idx_new", changes[1].ReplacedBy)
	require.NotNil(t, changes[2].Renames)
	assert.Equal(t, "events_name_idx_new", changes[2].Renames.Index)
}

// A DROP INDEX CONCURRENTLY of the old index that stops part-way leaves it
// invalid beside the valid replacement, which then enforces the rule alone.
// The plan refuses, naming the statement that finishes the drop, rather than
// dropping the replacement as an index the desired table does not name.
func TestDiffChangedIndexRefusesAnInterruptedDropOfTheOldIndex(t *testing.T) {
	live := base()
	live.Indexes = []Index{
		{Name: "events_name_idx", Def: liveNameIndex, Invalid: true},
		{Name: "events_name_idx_new", Def: builtNameIndex},
	}

	_, err := Diff("public", live, desiredUniqueName())
	require.ErrorIs(t, err, ErrUnsupportedChange)
	var unsupportedErr *UnsupportedChangeError
	require.ErrorAs(t, err, &unsupportedErr)
	assert.Equal(t, CauseReplacementIndexName, unsupportedErr.Cause)
	assert.Contains(t, err.Error(), `index "events_name_idx" is invalid, and its replacement "events_name_idx_new" is valid with the desired definition`)
	assert.Contains(t, err.Error(), `run DROP INDEX CONCURRENTLY "public"."events_name_idx" and plan again`)
}

// A valid index under the temporary name that a new unique constraint
// adopts belongs to that constraint. The plan adopts it and builds the
// desired index under its own name; it never renames the adopted index from
// under the key.
func TestDiffChangedIndexLeavesAnAdoptedTemporaryNameToItsConstraint(t *testing.T) {
	live := base()
	live.Indexes = []Index{{Name: "events_name_idx_new", Def: builtNameIndex}}
	desired := desiredUniqueName()
	desired.Constraints = append(desired.Constraints, Constraint{Name: "events_name_idx_new", Def: "UNIQUE (name)", IndexDef: builtNameIndex})

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER TABLE "public"."events" ADD CONSTRAINT "events_name_idx_new" UNIQUE USING INDEX "events_name_idx_new"`,
		`CREATE UNIQUE INDEX events_name_idx ON public.events USING btree (name)`,
	}, sqls(changes))
}

// An index a foreign key references cannot be dropped while the key
// remains, so a plan that removes or changes one is refused at plan time,
// naming the key. A changed one would otherwise build its whole replacement
// before the drop failed, on every run.
func TestDiffRefusesDroppingAnIndexAForeignKeyReferences(t *testing.T) {
	referenced := func() Model {
		m := base()
		m.Indexes = []Index{{Name: "events_name_idx", Def: wantNameIndex, ReferencedBy: []IncomingForeignKey{
			{Schema: "public", Table: "tickets", Constraint: "tickets_event_name_fkey"},
		}}}
		return m
	}
	changed := desiredUniqueName()
	changed.Indexes[0].Def = "CREATE UNIQUE INDEX events_name_idx ON events USING btree (name) WHERE (id > 0)"
	removed := base()
	removed.Indexes = nil

	for name, tc := range map[string]struct {
		desired Model
		keep    string
	}{
		"changed": {desired: changed, keep: "keep the index's definition"},
		"removed": {desired: removed, keep: "keep the index"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Diff("public", referenced(), tc.desired)
			var unsupportedErr *UnsupportedChangeError
			require.ErrorAs(t, err, &unsupportedErr)
			assert.Equal(t, CauseReferencedIndex, unsupportedErr.Cause)
			assert.Contains(t, err.Error(), `index "events_name_idx" is referenced by foreign key "tickets_event_name_fkey" on table "public"."tickets"`)
			assert.Contains(t, err.Error(), `drop or change "tickets_event_name_fkey" first, or `+tc.keep)
		})
	}
}

// An index only a foreign key on the same table references is dropped once
// the plan has dropped that key, which goes first, so the plan drops both
// rather than refusing. A key on another table still refuses it.
func TestDiffDropsAnIndexOnceTheSelfReferencingKeyOnItIsDropped(t *testing.T) {
	live := base()
	live.Columns = append(live.Columns, Column{Name: "parent_name", Type: "character varying(50)"})
	live.Constraints = append(live.Constraints, Constraint{
		Name: "events_parent_fkey", Def: "FOREIGN KEY (parent_name) REFERENCES events(name)", ForeignKey: true,
	})
	live.Indexes = []Index{{Name: "events_name_idx", Def: wantNameIndex, ReferencedBy: []IncomingForeignKey{
		{Schema: "public", Table: "events", Constraint: "events_parent_fkey"},
	}}}
	desired := base()
	desired.Columns = append(desired.Columns, Column{Name: "parent_name", Type: "character varying(50)"})
	desired.Indexes = nil

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER TABLE "public"."events" DROP CONSTRAINT "events_parent_fkey"`,
		`DROP INDEX "public"."events_name_idx"`,
	}, sqls(changes))

	live.Indexes[0].ReferencedBy = append(live.Indexes[0].ReferencedBy,
		IncomingForeignKey{Schema: "public", Table: "tickets", Constraint: "tickets_event_name_fkey"})
	_, err = Diff("public", live, desired)
	var unsupportedErr *UnsupportedChangeError
	require.ErrorAs(t, err, &unsupportedErr)
	assert.Equal(t, CauseReferencedIndex, unsupportedErr.Cause)
	assert.Contains(t, err.Error(), `referenced by foreign key "tickets_event_name_fkey"`)
}

// On a partitioned parent, whose index has no concurrent drop, a leftover
// build under the temporary name is cleared with the plain DROP INDEX, and
// the refusal names that statement and the lock it takes. The leftover is an
// unfinished partitioned index build the file does not declare, so the
// refusal also names the plan without the index change, which drops it as
// its proven drop.
func TestDiffPartitionedReplacementNamesThePlainDrop(t *testing.T) {
	live, desired := base(), desiredUniqueName()
	live.PartitionKey, desired.PartitionKey = "RANGE (id)", "RANGE (id)"
	live.Indexes = append(live.Indexes, Index{Name: "events_name_idx_new", Def: "CREATE INDEX events_name_idx_new ON events USING btree (id)", Invalid: true})
	_, err := Diff("public", live, desired)
	require.ErrorIs(t, err, ErrUnsupportedChange)
	var u *UnsupportedChangeError
	require.ErrorAs(t, err, &u)
	assert.Equal(t, CauseReplacementIndexName, u.Cause)
	assert.Contains(t, err.Error(), `run DROP INDEX "public"."events_name_idx_new" when a lock on the table and every partition is acceptable and plan again, `+
		`or first run the desired file without this index change, whose plan drops "events_name_idx_new" as an unfinished partitioned index build's leftover without --accept-blocking, still with --expect-fingerprint and --allow-destructive`)

	// The plan the refusal names: the file without the index change drops
	// the leftover as an invalid index it does not redefine.
	unchanged := base()
	unchanged.PartitionKey = "RANGE (id)"
	changes, err := Diff("public", live, unchanged)
	require.NoError(t, err)
	require.Equal(t, []string{`DROP INDEX "public"."events_name_idx_new"`}, sqls(changes))
	require.NotNil(t, changes[0].Drops)
	assert.Equal(t, DroppedIndex, changes[0].Drops.Kind)
	assert.True(t, changes[0].Drops.Invalid)
	assert.False(t, changes[0].Drops.Redefined)
	assert.Empty(t, changes[0].ReplacedBy)
}

// A partitioned parent's unique constraint that the file declares as a
// unique index of its name is replaced build-first like a plain table's:
// the index is built under the temporary name while the constraint keeps
// rejecting duplicates, the constraint is dropped only while that build is
// in place, and the build is renamed to the constraint's name.
func TestDiffReplacesAPartitionedParentsUniqueConstraintWithAnIndex(t *testing.T) {
	live, desired := swapConstraintTable(), swapIndexTable(swapIndexDef)
	live.PartitionKey, desired.PartitionKey = "RANGE (id)", "RANGE (id)"
	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	temp, err := statement.RenameIndex(swapIndexDef, "events_email_key_new")
	require.NoError(t, err)
	create, err := statement.Qualify(temp, "public")
	require.NoError(t, err)
	require.Equal(t, []string{
		create,
		`ALTER TABLE "public"."events" DROP CONSTRAINT "events_email_key"`,
		`ALTER INDEX "public"."events_email_key_new" RENAME TO "events_email_key"`,
	}, sqls(changes))
	assert.Equal(t, ChangeDropConstraint, changes[1].Kind)
	assert.Equal(t, &IndexReplacement{Index: "events_email_key_new", Def: temp}, changes[1].Replacement,
		"the constraint is dropped only while the new index is in place")
	assert.Equal(t, &IndexRename{Index: "events_email_key_new", Def: temp}, changes[2].Renames)
}

// On a partitioned parent an invalid old index beside a valid replacement
// is not an interrupted concurrent drop, since the parent has none: it
// means a partition has no index attached. The refusal says so and names
// the plain DROP INDEX, with no build to wait for.
func TestDiffPartitionedReplacementRefusesAnInvalidOldIndexAsAnUnattachedPartition(t *testing.T) {
	live, desired := base(), desiredUniqueName()
	live.PartitionKey, desired.PartitionKey = "RANGE (id)", "RANGE (id)"
	live.Indexes = []Index{
		{Name: "events_name_idx", Def: liveNameIndex, Invalid: true},
		{Name: "events_name_idx_new", Def: builtNameIndex},
	}
	_, err := Diff("public", live, desired)
	require.ErrorIs(t, err, ErrUnsupportedChange)
	var u *UnsupportedChangeError
	require.ErrorAs(t, err, &u)
	assert.Equal(t, CauseReplacementIndexName, u.Cause)
	assert.Equal(t, `unsupported schema change: index "events_name_idx" is invalid, so a partition has no index attached to it, and its replacement "events_name_idx_new" is valid with the desired definition; run DROP INDEX "public"."events_name_idx" when a lock on the table and every partition is acceptable and plan again, and the plan renames "events_name_idx_new"`, err.Error())
}

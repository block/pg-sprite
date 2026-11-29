package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An index the file declares under a new name, with its definition
// otherwise unchanged, is renamed: the index keeps serving, and a unique
// one keeps rejecting duplicates, instead of being dropped and rebuilt.
func TestDiffRenamesAnIndexWhoseNameAloneChanges(t *testing.T) {
	for name, tc := range map[string]struct{ live, desired Index }{
		"a unique index": {
			live:    Index{Name: "events_code_uq", Def: "CREATE UNIQUE INDEX events_code_uq ON events USING btree (lower((name)::text))"},
			desired: Index{Name: "events_code_lower_uq", Def: "CREATE UNIQUE INDEX events_code_lower_uq ON events USING btree (lower((name)::text))"},
		},
		"a plain index": {
			live:    Index{Name: "events_name_idx", Def: "CREATE INDEX events_name_idx ON events USING btree (name)"},
			desired: Index{Name: "events_by_name", Def: "CREATE INDEX events_by_name ON events USING btree (name)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			live, desired := base(), base()
			live.Indexes = []Index{tc.live}
			desired.Indexes = []Index{tc.desired}
			changes, err := Diff("public", live, desired)
			require.NoError(t, err)
			require.Len(t, changes, 1)
			assert.Equal(t, `ALTER INDEX "public".`+quoted(tc.live.Name)+` RENAME TO `+quoted(tc.desired.Name), changes[0].SQL)
			assert.Equal(t, ChangeRenameIndex, changes[0].Kind)
			assert.False(t, changes[0].Destructive)
			assert.Equal(t, &IndexRename{Index: tc.live.Name, Def: tc.live.Def}, changes[0].Renames,
				"the rename carries the definition it matched, for the run to check")
		})
	}

	t.Run("an invalid index is rebuilt, not renamed", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{{Name: "events_old_idx", Def: "CREATE INDEX events_old_idx ON events USING btree (name)", Invalid: true}}
		desired.Indexes = []Index{{Name: "events_by_name", Def: "CREATE INDEX events_by_name ON events USING btree (name)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{`CREATE INDEX events_by_name ON public.events USING btree (name)`}, sqls(changes),
			"an unfinished build is left to the build path")
	})

	t.Run("two live copies pair one way", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{
			{Name: "events_b_idx", Def: "CREATE INDEX events_b_idx ON events USING btree (name)"},
			{Name: "events_a_idx", Def: "CREATE INDEX events_a_idx ON events USING btree (name)"},
		}
		desired.Indexes = []Index{{Name: "events_by_name", Def: "CREATE INDEX events_by_name ON events USING btree (name)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`ALTER INDEX "public"."events_a_idx" RENAME TO "events_by_name"`,
			`DROP INDEX "public"."events_b_idx"`,
		}, sqls(changes))
		assert.Equal(t, "events_by_name", changes[1].LookupsKeptBy,
			"the other copy is dropped once the renamed one answers its lookups")
	})
}

// A uniqueness the file moves to another name or another kind of object is
// replaced before it is dropped: the plan builds the new unique index or adds
// the new unique constraint first, so duplicates are rejected throughout and
// a build that fails leaves the old uniqueness in place.
func TestDiffDropsAUniquenessOnlyAfterItsReplacement(t *testing.T) {
	t.Run("a unique constraint declared again as a unique index", func(t *testing.T) {
		live, desired := keyed(), keyed()
		live.Constraints[1] = Constraint{Name: "events_email_key", Def: "UNIQUE (email) INCLUDE (name)"}
		desired.Constraints = desired.Constraints[:1]
		desired.Indexes = append(desired.Indexes, Index{Name: "events_email_uq", Def: "CREATE UNIQUE INDEX events_email_uq ON events USING btree (email) INCLUDE (name)"})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`CREATE UNIQUE INDEX events_email_uq ON public.events USING btree (email) INCLUDE (name)`,
			`ALTER TABLE "public"."events" DROP CONSTRAINT "events_email_key"`,
		}, sqls(changes))
	})

	t.Run("a unique index renamed with another predicate", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{{Name: "events_name_uq", Def: "CREATE UNIQUE INDEX events_name_uq ON events USING btree (name)"}}
		desired.Indexes = []Index{{Name: "events_live_name_uq", Def: "CREATE UNIQUE INDEX events_live_name_uq ON events USING btree (name) WHERE (id > 0)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`CREATE UNIQUE INDEX events_live_name_uq ON public.events USING btree (name) WHERE id > 0`,
			`DROP INDEX "public"."events_name_uq"`,
		}, sqls(changes))
	})

	t.Run("a foreign key declared again under another name", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_id_fk", Def: "FOREIGN KEY (id) REFERENCES accounts(id)", ForeignKey: true})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_fkey", Def: "FOREIGN KEY (id) REFERENCES accounts(id)", ForeignKey: true})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		require.NotEmpty(t, changes)
		last := changes[len(changes)-1]
		assert.Equal(t, `ALTER TABLE "public"."events" DROP CONSTRAINT "events_id_fk"`, last.SQL, "the old key is dropped after the new one is added: %v", sqls(changes))
		assert.Contains(t, changes[0].SQL, "ADD CONSTRAINT events_id_fkey FOREIGN KEY (id)")
	})

	t.Run("a check constraint declared again under another name", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_id_check", Def: "CHECK ((id > 0))"})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_positive", Def: "CHECK ((id > 0))"})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`ALTER TABLE "public"."events" ADD CONSTRAINT "events_id_positive" CHECK ((id > 0))`,
			`ALTER TABLE "public"."events" DROP CONSTRAINT "events_id_check"`,
		}, sqls(changes))
	})

	t.Run("a unique index removed while another index becomes unique", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{
			{Name: "events_email_lookup", Def: "CREATE INDEX events_email_lookup ON events USING btree (lower(email))"},
			{Name: "legacy_email_uq", Def: "CREATE UNIQUE INDEX legacy_email_uq ON events USING btree (email)"},
		}
		desired.Indexes = []Index{{Name: "events_email_lookup", Def: "CREATE UNIQUE INDEX events_email_lookup ON events USING btree (lower(email))"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`CREATE UNIQUE INDEX events_email_lookup_new ON public.events USING btree (lower(email))`,
			`DROP INDEX "public"."events_email_lookup"`,
			`ALTER INDEX "public"."events_email_lookup_new" RENAME TO "events_email_lookup"`,
			`DROP INDEX "public"."legacy_email_uq"`,
		}, sqls(changes), "the old uniqueness waits for the index that becomes unique")
	})

	t.Run("a unique index removed while a unique constraint changes", func(t *testing.T) {
		live, desired := keyed(), keyed()
		live.Indexes = []Index{{Name: "legacy_email_uq", Def: "CREATE UNIQUE INDEX legacy_email_uq ON events USING btree (email)"}}
		desired.Constraints[1] = Constraint{Name: desired.Constraints[1].Name, Def: "UNIQUE (email, name)"}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		require.NotEmpty(t, changes)
		assert.Equal(t, `DROP INDEX "public"."legacy_email_uq"`, changes[len(changes)-1].SQL,
			"the old uniqueness waits for the changed constraint: %v", sqls(changes))
	})

	t.Run("a unique index the file relaxes to a plain index waits for its lookups", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{{Name: "events_name_uq", Def: "CREATE UNIQUE INDEX events_name_uq ON events USING btree (name)"}}
		desired.Indexes = []Index{{Name: "events_name_idx", Def: "CREATE INDEX events_name_idx ON events USING btree (name)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		require.Equal(t, []string{
			`CREATE INDEX events_name_idx ON public.events USING btree (name)`,
			`DROP INDEX "public"."events_name_uq"`,
		}, sqls(changes), "the plain index serves the unique index's lookups, so the drop waits for it")
		assert.Equal(t, "events_name_idx", changes[1].LookupsKeptBy)
		assert.Empty(t, changes[1].UniquenessKeptBy, "a plain index keeps no rule")
	})

	t.Run("a unique constraint the file relaxes to a plain index waits for its lookups", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_name_key", Def: "UNIQUE (name)"})
		live.Indexes = nil
		desired.Indexes = []Index{{Name: "events_name_idx", Def: "CREATE INDEX events_name_idx ON events USING btree (name)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		require.Equal(t, []string{
			`CREATE INDEX events_name_idx ON public.events USING btree (name)`,
			`ALTER TABLE "public"."events" DROP CONSTRAINT "events_name_key"`,
		}, sqls(changes), "the plain index serves the constraint's lookups, so the drop waits for it")
		assert.Equal(t, "events_name_idx", changes[1].LookupsKeptBy)
	})

	t.Run("a unique constraint with INCLUDE columns drops first", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_name_key", Def: "UNIQUE (name) INCLUDE (id)"})
		live.Indexes = nil
		desired.Indexes = []Index{{Name: "events_name_idx", Def: "CREATE INDEX events_name_idx ON events USING btree (name)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		require.Equal(t, []string{
			`ALTER TABLE "public"."events" DROP CONSTRAINT "events_name_key"`,
			`CREATE INDEX events_name_idx ON public.events USING btree (name)`,
		}, sqls(changes), "an index without the INCLUDE columns does not offer the same index-only scans")
		assert.Empty(t, changes[0].LookupsKeptBy)
	})

	t.Run("a unique index the file removes outright drops first", func(t *testing.T) {
		live, desired := base(), base()
		live.Indexes = []Index{{Name: "events_name_uq", Def: "CREATE UNIQUE INDEX events_name_uq ON events USING btree (name)"}}
		desired.Indexes = []Index{{Name: "events_name_lower", Def: "CREATE INDEX events_name_lower ON events USING btree (lower(name))"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			`DROP INDEX "public"."events_name_uq"`,
			`CREATE INDEX events_name_lower ON public.events USING btree (lower(name))`,
		}, sqls(changes), "nothing replaces its rule or serves its lookups, so nothing waits")
	})

	t.Run("a plan that drops a column drops the index, then the column, after the build", func(t *testing.T) {
		live, desired := keyed(), keyed()
		live.Columns = append(live.Columns, Column{Name: "legacy", Type: "text"})
		live.Indexes = []Index{{Name: "events_legacy_uq", Def: "CREATE UNIQUE INDEX events_legacy_uq ON events USING btree (legacy)"}}
		desired.Indexes = []Index{{Name: "events_email_uq", Def: "CREATE UNIQUE INDEX events_email_uq ON events USING btree (email)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"CREATE UNIQUE INDEX events_email_uq ON public.events USING btree (email)",
			`DROP INDEX "public"."events_legacy_uq"`,
			`ALTER TABLE "public"."events" DROP COLUMN "legacy"`,
		}, sqls(changes))
	})

	t.Run("a plan that retypes a column keeps its drops first", func(t *testing.T) {
		live, desired := keyed(), keyed()
		live.Indexes = []Index{{Name: "events_name_uq", Def: "CREATE UNIQUE INDEX events_name_uq ON events USING btree (name)"}}
		desired.Columns[1].Type = "text"
		desired.Indexes = []Index{{Name: "events_email_uq", Def: "CREATE UNIQUE INDEX events_email_uq ON events USING btree (email)"}}
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		assert.Equal(t, `DROP INDEX "public"."events_name_uq"`, changes[0].SQL)
	})
}

func quoted(name string) string { return `"` + name + `"` }

package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An added column changes the row type a SELECT * returns, so the plan
// that adds it names it as added.
func TestRowTypeAdvisoriesAddColumn(t *testing.T) {
	desired := base()
	desired.Columns = append(desired.Columns, Column{Name: "note", Type: "text"})

	changes, err := Diff("public", base(), desired)
	require.NoError(t, err)
	assert.Equal(t, []string{`ALTER TABLE "public"."events" ADD COLUMN "note" text`}, sqls(changes))
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnAdded}}, RowTypeAdvisories(changes))
}

// A dropped column leaves the row type of every statement whose result
// included it, and fails every statement that names it.
func TestRowTypeAdvisoriesDropColumn(t *testing.T) {
	live := base()
	live.Columns = append(live.Columns, Column{Name: "legacy", Type: "text"})

	changes, err := Diff("public", live, base())
	require.NoError(t, err)
	assert.Equal(t, []string{`ALTER TABLE "public"."events" DROP COLUMN "legacy"`}, sqls(changes))
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "legacy", Change: ColumnDropped}}, RowTypeAdvisories(changes))
}

// A retyped column changes the type of its field in every result that
// includes it, whether the server retypes it in place or copy-and-swap
// builds a new table with it.
func TestRowTypeAdvisoriesAlterColumnType(t *testing.T) {
	desired := base()
	desired.Columns[1].Type = "text"

	changes, err := Diff("public", base(), desired)
	require.NoError(t, err)
	assert.Equal(t, []string{`ALTER TABLE "public"."events" ALTER COLUMN "name" TYPE text`}, sqls(changes))
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "name", Change: ColumnRetyped}}, RowTypeAdvisories(changes))
}

// An index, a constraint, a default, and a NOT NULL keep every column and
// its type, so a prepared statement's result type is unchanged and the plan
// names no column.
func TestRowTypeAdvisoriesNoneWhenColumnsKeepTheirTypes(t *testing.T) {
	live := base()
	live.Columns = append(live.Columns, Column{Name: "status", Type: "text"})
	desired := base()
	desired.Columns = append(desired.Columns, Column{Name: "status", Type: "text", Default: "'new'::text", NotNull: true})
	desired.Constraints = append(desired.Constraints, Constraint{Name: "events_name_check", Def: "CHECK (((name)::text <> ''::text))"})
	desired.Indexes = append(desired.Indexes, Index{Name: "events_status_idx", Def: "CREATE INDEX events_status_idx ON events USING btree (status)"})

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER TABLE "public"."events" ALTER COLUMN "status" SET DEFAULT 'new'::text`,
		`ALTER TABLE "public"."events" ALTER COLUMN "status" SET NOT NULL`,
		`ALTER TABLE "public"."events" ADD CONSTRAINT "events_name_check" CHECK (((name)::text <> ''::text))`,
		`CREATE INDEX events_status_idx ON public.events USING btree (status)`,
	}, sqls(changes))
	assert.Empty(t, RowTypeAdvisories(changes))
}

// The advisories follow the plan's statements, one per column: the drop,
// then the adds in desired order, then the retype.
func TestRowTypeAdvisoriesFollowThePlan(t *testing.T) {
	live := base()
	live.Columns = append(live.Columns, Column{Name: "legacy", Type: "text"})
	desired := base()
	desired.Columns[1].Type = "text"
	desired.Columns = append(desired.Columns, Column{Name: "b", Type: "text"}, Column{Name: "a", Type: "text"})

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER TABLE "public"."events" DROP COLUMN "legacy"`,
		`ALTER TABLE "public"."events" ADD COLUMN "b" text`,
		`ALTER TABLE "public"."events" ADD COLUMN "a" text`,
		`ALTER TABLE "public"."events" ALTER COLUMN "name" TYPE text`,
	}, sqls(changes))
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryRowTypeChange, Column: "legacy", Change: ColumnDropped},
		{Kind: AdvisoryRowTypeChange, Column: "b", Change: ColumnAdded},
		{Kind: AdvisoryRowTypeChange, Column: "a", Change: ColumnAdded},
		{Kind: AdvisoryRowTypeChange, Column: "name", Change: ColumnRetyped},
	}, RowTypeAdvisories(changes))
}

// A desired file cannot express a rename: a column under a new name is a
// drop of the old column and an add of the new one, so the plan reports
// both, the old name first.
func TestRowTypeAdvisoriesRenamedColumnIsADropAndAnAdd(t *testing.T) {
	live := base()
	live.Columns = append(live.Columns, Column{Name: "note", Type: "text"})
	desired := base()
	desired.Columns = append(desired.Columns, Column{Name: "memo", Type: "text"})

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`ALTER TABLE "public"."events" DROP COLUMN "note"`,
		`ALTER TABLE "public"."events" ADD COLUMN "memo" text`,
	}, sqls(changes))
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnDropped},
		{Kind: AdvisoryRowTypeChange, Column: "memo", Change: ColumnAdded},
	}, RowTypeAdvisories(changes))
}

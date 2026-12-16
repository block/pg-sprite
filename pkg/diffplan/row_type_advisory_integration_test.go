package diffplan_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// The row-type-change advisory rests on PostgreSQL refusing to run a
// prepared statement whose result type changed after it was prepared. One
// session prepares a SELECT * and a SELECT of named columns on the table;
// another adds a column. The SELECT * fails with feature_not_supported
// (0A000, "cached plan must not change result type") on every run, inside a
// transaction too, until the session prepares it again; the named columns
// keep their result type and run.
func TestServerFailsAPreparedSelectStarAfterAddColumn(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.t (
    id   bigint PRIMARY KEY,
    name text
);
INSERT INTO %[1]s.t VALUES (1, 'a');
`, schema))
	require.NoError(t, err)

	app, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer app.Release()
	for _, sql := range []string{
		fmt.Sprintf("PREPARE s_star AS SELECT * FROM %s.t WHERE id = $1", schema),
		fmt.Sprintf("PREPARE s_named AS SELECT id, name FROM %s.t WHERE id = $1", schema),
		"EXECUTE s_star(1)",
		"EXECUTE s_named(1)",
	} {
		_, err = app.Exec(t.Context(), sql)
		require.NoError(t, err, sql)
	}

	// The pool hands the schema change another session, as pg-sprite's
	// own connection would be.
	_, err = pool.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", schema))
	require.NoError(t, err)

	requireCachedPlanError(t, app, "EXECUTE s_star(1)")
	requireCachedPlanError(t, app, "EXECUTE s_star(1)")
	_, err = app.Exec(t.Context(), "BEGIN")
	require.NoError(t, err)
	requireCachedPlanError(t, app, "EXECUTE s_star(1)")
	_, err = app.Exec(t.Context(), "ROLLBACK")
	require.NoError(t, err)

	_, err = app.Exec(t.Context(), "EXECUTE s_named(1)")
	assert.NoError(t, err, "a statement whose result lists only columns the change leaves alone keeps running")

	for _, sql := range []string{
		"DEALLOCATE s_star",
		fmt.Sprintf("PREPARE s_star AS SELECT * FROM %s.t WHERE id = $1", schema),
		"EXECUTE s_star(1)",
	} {
		_, err = app.Exec(t.Context(), sql)
		assert.NoError(t, err, "preparing the statement again clears the error: %s", sql)
	}
}

// requireCachedPlanError runs sql on conn and requires PostgreSQL to refuse
// it as a prepared statement whose result type changed.
func requireCachedPlanError(t *testing.T, conn *pgxpool.Conn, sql string) {
	t.Helper()
	_, err := conn.Exec(t.Context(), sql)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "%s fails with a server error: %v", sql, err)
	assert.Equal(t, "0A000", pgErr.Code, "feature_not_supported for %s", sql)
}

// planEvents creates schema.events from liveDDL and plans desiredDDL
// against it.
func planEvents(t *testing.T, liveDDL, desiredDDL string) plan.Report {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(liveDDL, schema))
	require.NoError(t, err)
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema:  schema,
		Desired: parseDesired(t, desiredDDL),
	})
	require.NoError(t, err)
	return report
}

// An added column changes the row type a SELECT * returns: the plan adds it
// natively and names it in a row-type-change advisory, which changes
// neither the disposition nor the fingerprint.
func TestPlanAddColumnReportsRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %s.events (
    id   bigint PRIMARY KEY,
    name text
);
`, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name text,
    note text
);
`)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeAddColumn, report.Statements[0].Kind)
	assert.Equal(t, planner.RouteNative, report.Statements[0].Route)
	assert.Equal(t, []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnAdded}}, report.Advisories)
	assert.Equal(t, plan.Fingerprint(report.Statements), report.Fingerprint, "an advisory is not part of the plan's identity")
}

// A dropped column leaves every result that included it, so the plan's drop
// names it.
func TestPlanDropColumnReportsRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %s.events (
    id     bigint PRIMARY KEY,
    name   text,
    legacy text
);
`, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name text
);
`)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeDropColumn, report.Statements[0].Kind)
	assert.Equal(t, []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "legacy", Change: schemadiff.ColumnDropped}}, report.Advisories)
}

// Widening a varchar retypes the column in place, without a rewrite, but
// still changes the type of its field in every result that includes it.
func TestPlanAlterColumnTypeInPlaceReportsRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %s.events (
    id   bigint PRIMARY KEY,
    name varchar(50)
);
`, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name varchar(100)
);
`)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeAlterType, report.Statements[0].Kind)
	assert.Equal(t, planner.RouteNative, report.Statements[0].Route)
	assert.Equal(t, []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "name", Change: schemadiff.ColumnRetyped}}, report.Advisories)
}

// A drop the plan refuses, because a view reads the column, leaves the
// table as it is, so the plan names no column whose row type it changes.
func TestPlanRefusedDropColumnReportsNoRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %[1]s.events (
    id     bigint PRIMARY KEY,
    name   text,
    legacy text
);
CREATE VIEW %[1]s.events_v AS SELECT id, legacy FROM %[1]s.events;
`, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name text
);
`)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeDropColumn, report.Statements[0].Kind)
	assert.Equal(t, router.DispositionRefuse, report.Statements[0].Disposition, "a view reads the column")
	assert.Empty(t, report.Advisories, "the refused drop leaves the row type alone")
}

// A plan on a table with an unfinished build that also adds and drops a
// column reports the invalid index first, then one row-type-change per
// column in plan order: the add, then the drop, which goes last.
func TestPlanReportsTheInvalidIndexBeforeTheColumnChanges(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	seedAbandonedUniqueBuild(t, pool, schema)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.events ADD COLUMN legacy text", schema))
	require.NoError(t, err)

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema,
		Desired: parseDesired(t, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name text NOT NULL,
    note text
);
`),
	})
	require.NoError(t, err)
	kinds := make([]schemadiff.ChangeKind, len(report.Statements))
	for i, st := range report.Statements {
		kinds[i] = st.Kind
	}
	assert.Equal(t, []schemadiff.ChangeKind{schemadiff.ChangeAddColumn, schemadiff.ChangeDropColumn}, kinds)
	assert.Equal(t, []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "events_name_key"},
		{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnAdded},
		{Kind: schemadiff.AdvisoryRowTypeChange, Column: "legacy", Change: schemadiff.ColumnDropped},
	}, report.Advisories)
}

// An integer to bigint retype rewrites the table, so it routes to
// copy-and-swap. The swap points the name at a new table, PostgreSQL
// re-analyzes a prepared statement against it, and the retyped field
// changes its result type the same way, so the plan names the column.
func TestPlanCopyAndSwapRetypeReportsRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %s.events (
    id     bigint PRIMARY KEY,
    amount integer
);
`, `
CREATE TABLE events (
    id     bigint PRIMARY KEY,
    amount bigint
);
`)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeAlterType, report.Statements[0].Kind)
	assert.Equal(t, planner.RouteCopyAndSwap, report.Statements[0].Route)
	assert.Equal(t, []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "amount", Change: schemadiff.ColumnRetyped}}, report.Advisories)
}

// An index and a constraint keep every column and its type, so no prepared
// statement's result type changes and the plan carries no advisory.
func TestPlanIndexAndConstraintReportNoRowTypeChange(t *testing.T) {
	report := planEvents(t, `
CREATE TABLE %s.events (
    id   bigint PRIMARY KEY,
    name text
);
`, `
CREATE TABLE events (
    id   bigint PRIMARY KEY,
    name text,
    CONSTRAINT events_name_check CHECK (name <> '')
);

CREATE INDEX events_name_idx ON events (name);
`)
	kinds := make([]schemadiff.ChangeKind, len(report.Statements))
	for i, st := range report.Statements {
		kinds[i] = st.Kind
	}
	assert.ElementsMatch(t, []schemadiff.ChangeKind{schemadiff.ChangeAddConstraint, schemadiff.ChangeCreateIndex}, kinds)
	assert.Empty(t, report.Advisories)
}

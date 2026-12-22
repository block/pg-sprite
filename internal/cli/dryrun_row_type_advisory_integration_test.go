package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// rowTypeOrdersFixture creates schema.orders with a row in it, for the
// alter dry runs below.
func rowTypeOrdersFixture(t *testing.T) (url, schema string) {
	t.Helper()
	url = testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema = testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.orders (
    id     bigint PRIMARY KEY,
    name   varchar(50),
    qty    integer,
    legacy text
);
INSERT INTO %[1]s.orders VALUES (1, 'a', 1, 'x');
`, schema))
	require.NoError(t, err)
	return url, schema
}

// rowTypeChange is the row-type-change advisory for a column the statement
// changes by change.
func rowTypeChange(column string, change schemadiff.ColumnChange) schemadiff.Advisory {
	return schemadiff.Advisory{Kind: schemadiff.AdvisoryRowTypeChange, Column: column, Change: change}
}

// requireExecutablePlanWithAdvisories requires the dry run's plan to be
// executable, exit 0, and carry exactly want as its advisories (see
// requirePlanWithAdvisories).
func requireExecutablePlanWithAdvisories(t *testing.T, cmd *MigrateCmd, want []schemadiff.Advisory) plan.Report {
	t.Helper()
	return requirePlanWithAdvisories(t, cmd, router.DispositionExecute, want)
}

// requirePlanWithAdvisories requires the dry run's JSON plan to have
// disposition and exactly want as its advisories, with a fingerprint over
// its statements alone, and its text plan, which exits the same way as the
// JSON one, to print a row-type-change warning for each column in want.
func requirePlanWithAdvisories(t *testing.T, cmd *MigrateCmd, disposition router.Disposition, want []schemadiff.Advisory) plan.Report {
	t.Helper()
	report := dryRunPlanOf(t, cmd)
	assert.Equal(t, disposition, report.Disposition, "the advisory changes no disposition")
	assert.Equal(t, want, report.Advisories)
	assert.Equal(t, report.ComputeFingerprint(), report.Fingerprint, "the advisory is not part of the plan's identity")

	cmd.JSON = false
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	if disposition == router.DispositionExecute {
		require.NoError(t, err, "the text dry run exits 0 too")
	} else {
		require.ErrorIs(t, err, verdict.ErrRefused, "the text dry run exits with the refusal code too")
	}
	for _, a := range want {
		assert.Contains(t, out.String(), "warning[row-type-change]:\n  "+a.Subject())
	}
	if len(want) == 0 {
		assert.NotContains(t, out.String(), "row-type-change")
	}
	return report
}

// ADD COLUMN with no default is a catalog-only change, and the column
// still changes the row type a prepared SELECT * returns.
func TestMigrateDryRunAddColumnReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders ADD COLUMN note text`, schema))
	report := requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{rowTypeChange("note", schemadiff.ColumnAdded)})
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteNative, report.Statements[0].Route)
}

// DROP COLUMN is destructive, so the dry run plans it only under the
// acknowledgement the run takes; the dropped column leaves every result
// that included it.
func TestMigrateDryRunDropColumnReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders DROP COLUMN legacy`, schema))
	cmd.AllowDestructive = schema + ".orders"
	requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{rowTypeChange("legacy", schemadiff.ColumnDropped)})
}

// Widening a varchar relabels the column without a rewrite, and still
// changes the type of its field in every result that includes it.
func TestMigrateDryRunRelabelRetypeReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN name TYPE varchar(100)`, schema))
	report := requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{rowTypeChange("name", schemadiff.ColumnRetyped)})
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteNative, report.Statements[0].Route)
}

// An integer to bigint retype rewrites the table, so with the route open
// it runs through copy-and-swap, whose swap points the name at a new table
// that PostgreSQL analyzes a prepared statement against again.
func TestMigrateDryRunCopySwapRetypeReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint`, schema))
	cmd.CopyAndSwap = true
	cmd.FreeDisk = byteSize(testutil.UnlimitedDisk)
	cmd.BlockWrites = schema + ".orders"
	report := requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{rowTypeChange("qty", schemadiff.ColumnRetyped)})
	require.Len(t, report.Statements, 1)
	assert.Equal(t, router.BackendCopyAndSwap, report.Statements[0].Backend)
}

// An added column with an inline UNIQUE has a safer form, the plain add and
// then an online constraint build, which the planner names but cannot build
// from one statement, so the plan is rewrite-required and exits 2. The
// advisory is about the column the statement adds, however it runs, so the
// refused plan names it too, and its disposition and exit stay the same.
func TestMigrateDryRunSaferIdiomAddColumnReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders ADD COLUMN code text UNIQUE`, schema))
	report := requirePlanWithAdvisories(t, cmd, router.DispositionRewriteRequired, []schemadiff.Advisory{rowTypeChange("code", schemadiff.ColumnAdded)})
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.Equal(t, planner.ReasonSaferIdiom, report.Statements[0].Decisions[0].Reason)
}

// A column rename breaks the application's queries that name the old
// column, so the planner refuses it as rewrite-required and exits 2. It
// also changes the row type a prepared SELECT * returns, so the refused plan
// names the column by its new name and its old one, the name a failing
// statement still uses, and its disposition and exit stay the same.
func TestMigrateDryRunRenameColumnReportsRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders RENAME COLUMN legacy TO memo`, schema))
	renamed := rowTypeChange("memo", schemadiff.ColumnRenamed)
	renamed.PreviousColumn = "legacy"
	report := requirePlanWithAdvisories(t, cmd, router.DispositionRewriteRequired, []schemadiff.Advisory{renamed})
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.Equal(t, planner.ReasonAppBreakingRename, report.Statements[0].Decisions[0].Reason)
}

// One statement that adds a column, retypes another, and sets that one's
// default reports the add and the retype, in statement order, and nothing
// for the default.
func TestMigrateDryRunMultipleOperationsReportEachRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders
    ADD COLUMN note text,
    ALTER COLUMN name TYPE varchar(100),
    ALTER COLUMN name SET DEFAULT 'unnamed'`, schema))
	requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{
		rowTypeChange("note", schemadiff.ColumnAdded),
		rowTypeChange("name", schemadiff.ColumnRetyped),
	})
}

// Dropping a column and adding it back under its name in one statement,
// which PostgreSQL runs as the drop and then the add, reports both, in that
// order, since each says what happens to the column's field.
func TestMigrateDryRunDropAndAddSameColumnReportsBoth(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.orders
    DROP COLUMN legacy,
    ADD COLUMN legacy varchar(40)`, schema))
	cmd.AllowDestructive = schema + ".orders"
	requireExecutablePlanWithAdvisories(t, cmd, []schemadiff.Advisory{
		rowTypeChange("legacy", schemadiff.ColumnDropped),
		rowTypeChange("legacy", schemadiff.ColumnAdded),
	})
}

// A statement that leaves the live table as it is changes no row type, so
// the plan carries no advisory: the server skips ADD COLUMN IF NOT EXISTS of
// a column the table has and DROP COLUMN IF EXISTS of one it lacks, and a
// retype to the column's own type changes nothing.
func TestMigrateDryRunNoOpStatementsReportNoRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	for _, sql := range []string{
		fmt.Sprintf(`ALTER TABLE %s.orders ADD COLUMN IF NOT EXISTS name text`, schema),
		fmt.Sprintf(`ALTER TABLE %s.orders DROP COLUMN IF EXISTS nonexistent`, schema),
		fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN name TYPE varchar(50)`, schema),
	} {
		t.Run(sql, func(t *testing.T) {
			cmd := newMigrateCmd(url, sql)
			cmd.AllowDestructive = schema + ".orders"
			assert.Empty(t, dryRunPlanOf(t, cmd).Advisories)
		})
	}
}

// A table that does not exist has no prepared statements to break, and the
// plan is refused, so it carries no advisory for the column it would add.
func TestMigrateDryRunMissingTableReportsNoRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.nope ADD COLUMN note text`, schema))
	report := dryRunPlanOf(t, cmd)
	require.NotNil(t, report.TableExists)
	assert.False(t, *report.TableExists)
	assert.Empty(t, report.Advisories)
}

// An index and a constraint keep every column and its type, so the plan
// carries no advisory.
func TestMigrateDryRunIndexAndConstraintReportNoRowTypeChange(t *testing.T) {
	url, schema := rowTypeOrdersFixture(t)
	for _, sql := range []string{
		fmt.Sprintf(`CREATE INDEX orders_qty_idx ON %s.orders (qty)`, schema),
		fmt.Sprintf(`ALTER TABLE %s.orders ADD CONSTRAINT orders_qty_check CHECK (qty > 0)`, schema),
	} {
		t.Run(sql, func(t *testing.T) {
			requireExecutablePlanWithAdvisories(t, newMigrateCmd(url, sql), nil)
		})
	}
}

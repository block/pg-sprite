package diffplan_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
)

// A desired file that adds a NOT NULL column with no default plans the add
// as refused when the table holds rows, since PostgreSQL would refuse it,
// and as metadata-only when the table is empty.
func TestPlanRefusesANotNullColumnWithoutDefaultOnATableWithRows(t *testing.T) {
	pool, schema := emptyCustomers(t)
	desired := `CREATE TABLE customers (id bigint PRIMARY KEY, tier text NOT NULL);`
	add := fmt.Sprintf("ALTER TABLE %s.customers ADD COLUMN tier text NOT NULL", schema)

	plan := func(t *testing.T) (router.Disposition, planner.Decision) {
		t.Helper()
		report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, desired)})
		require.NoError(t, err)
		require.Len(t, report.Statements, 1)
		require.Equal(t, add, report.Statements[0].SQL)
		require.Len(t, report.Statements[0].Decisions, 1)
		return report.Disposition, report.Statements[0].Decisions[0]
	}

	disposition, d := plan(t)
	assert.NotEqual(t, router.DispositionRefuse, disposition)
	assert.Equal(t, planner.ReasonMetadataOnly, d.Reason, "an empty table has no rows to fill")

	_, err := pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.customers VALUES (1)`, schema))
	require.NoError(t, err)
	disposition, d = plan(t)
	assert.Equal(t, router.DispositionRefuse, disposition)
	assert.Equal(t, planner.RouteRefuse, d.Route)
	assert.Equal(t, planner.ReasonNotNullWithoutDefault, d.Reason)
}

// A plan that assumes its tables hold rows, as one against a schema loaded
// only to be planned against does, refuses a NOT NULL column with no
// default on an empty table, as PostgreSQL would refuse it on the
// populated table the plan describes.
func TestPlanAssumingRowsRefusesANotNullColumnWithoutDefaultOnAnEmptyTable(t *testing.T) {
	pool, schema := emptyCustomers(t)
	desired := `CREATE TABLE customers (
    id bigint PRIMARY KEY,
    tier text NOT NULL
);`

	assertRefusesTierWithoutDefault(t, planAssumingRows(t, pool, schema, desired), schema)
}

// A file that declares row security is planned the same way: assuming its
// table holds rows, the NOT NULL column with no default is refused.
func TestPlanWithRowSecurityAssumingRowsRefusesANotNullColumnWithoutDefault(t *testing.T) {
	pool, schema := emptyCustomers(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.customers ENABLE ROW LEVEL SECURITY`, schema))
	require.NoError(t, err)
	desired, err := statement.ParseDesiredWithRowSecurity(`CREATE TABLE customers (id bigint PRIMARY KEY, tier text NOT NULL);
ALTER TABLE customers ENABLE ROW LEVEL SECURITY;`)
	require.NoError(t, err)

	report, err := diffplan.PlanWithRowSecurityAssumingRows(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assertRefusesTierWithoutDefault(t, report, schema)
}

// assertRefusesTierWithoutDefault checks that report refuses the one
// statement that adds tier to customers as a NOT NULL column with no default.
func assertRefusesTierWithoutDefault(t *testing.T, report plan.Report, schema string) {
	t.Helper()
	require.Len(t, report.Statements, 1)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.customers ADD COLUMN tier text NOT NULL", schema), report.Statements[0].SQL)
	require.Len(t, report.Statements[0].Decisions, 1)
	d := report.Statements[0].Decisions[0]
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
	assert.Equal(t, planner.RouteRefuse, d.Route)
	assert.Equal(t, planner.ReasonNotNullWithoutDefault, d.Reason)
	assert.Equal(t, "tier", d.Column)
}

// A plan that assumes its tables hold rows still runs a NOT NULL column
// that gets a value in every row: one with a constant default.
func TestPlanAssumingRowsRunsANotNullColumnWithADefault(t *testing.T) {
	pool, schema := emptyCustomers(t)
	desired := `CREATE TABLE customers (
    id bigint PRIMARY KEY,
    tier text NOT NULL DEFAULT 'free'
);`

	report := planAssumingRows(t, pool, schema, desired)
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.NotEqual(t, router.DispositionRefuse, report.Disposition)
	assert.Equal(t, planner.ReasonFastDefault, report.Statements[0].Decisions[0].Reason)
}

// A desired column whose domain DEFAULT fills every row plans as
// metadata-only on a table with rows, because the server fills it.
func TestPlanRunsANotNullColumnItsDomainFills(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE DOMAIN %[1]s.tier_type AS text DEFAULT 'free';
		CREATE TABLE %[1]s.customers (id bigint PRIMARY KEY);
		INSERT INTO %[1]s.customers VALUES (1)`, schema))
	require.NoError(t, err)
	desired := fmt.Sprintf(`CREATE TABLE customers (id bigint PRIMARY KEY, tier %s.tier_type NOT NULL);`, schema)
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, desired)})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.NotEqual(t, router.DispositionRefuse, report.Disposition)
	assert.Equal(t, planner.ReasonMetadataOnly, report.Statements[0].Decisions[0].Reason)
}

// emptyCustomers creates an empty customers table in a fresh schema.
func emptyCustomers(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.customers (id bigint PRIMARY KEY)`, schema))
	require.NoError(t, err)
	return pool, schema
}

// planAssumingRows plans desired against schema as a plan against a schema
// loaded only to be planned against does, treating every table as one that
// holds rows.
func planAssumingRows(t *testing.T, pool *pgxpool.Pool, schema, desired string) plan.Report {
	t.Helper()
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, desired), AssumeTablesHoldRows: true})
	require.NoError(t, err)
	return report
}

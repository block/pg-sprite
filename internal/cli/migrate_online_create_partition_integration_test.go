package cli

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A CREATE TABLE ... PARTITION OF plans as the online create of a
// partition: the dry run reports it executable on the partitioned parent
// with the online-create-partition execution and creates nothing, and the
// apply creates and attaches the table, which then carries the statement's
// bound. Its fingerprint differs from the same statement planned to run as
// written, so a pin cannot carry over to the blocking form.
func TestMigrateAlterCreatesAPartitionOnline(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`, schema))
	require.NoError(t, err)
	exists := func(table string) bool {
		t.Helper()
		var found bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&found))
		return found
	}
	create := fmt.Sprintf(`CREATE TABLE %[1]s.orders_2027
	    PARTITION OF %[1]s.orders
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	report := dryRunPlan(t, url, create)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, schema, report.Schema)
	assert.Equal(t, "orders", report.Table, "the plan reports on the partitioned parent")
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, planner.ExecutionOnlineCreatePartition, ps.Execution)
	assert.Equal(t, []string{ps.SQL}, ps.ExecSQL)
	assert.False(t, exists("orders_2027"), "the dry run creates nothing")
	asWritten := report
	asWritten.Statements = append(asWritten.Statements[:0:0], ps)
	asWritten.Statements[0].Execution = planner.ExecutionAutocommit
	assert.NotEqual(t, report.Fingerprint, asWritten.ComputeFingerprint())

	v, err := runMigrate(t, newMigrateCmd(url, create))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".orders", v.Table)
	var bound string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE oid = $1::regclass`,
		schema+".orders_2027").Scan(&bound))
	assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", bound)
}

// A CREATE TABLE ... PARTITION OF ... DEFAULT plans as the online create of
// a partition too, and the apply makes the table the parent's DEFAULT
// partition. A second DEFAULT partition is refused, by the dry run as by
// the apply, since a partitioned table has at most one; neither creates it.
func TestMigrateAlterCreatesADefaultPartitionOnline(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`, schema))
	require.NoError(t, err)
	create := fmt.Sprintf(`CREATE TABLE %[1]s.orders_rest
	    PARTITION OF %[1]s.orders
	    DEFAULT`, schema)

	report := dryRunPlan(t, url, create)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineCreatePartition, report.Statements[0].Execution)

	v, err := runMigrate(t, newMigrateCmd(url, create))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".orders", v.Table)
	var bound string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE oid = $1::regclass`,
		schema+".orders_rest").Scan(&bound))
	assert.Equal(t, "DEFAULT", bound)

	second := fmt.Sprintf(`CREATE TABLE %[1]s.orders_other
	    PARTITION OF %[1]s.orders
	    DEFAULT`, schema)
	dry := newMigrateCmd(url, second)
	dry.DryRun = true
	forecast, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, forecast.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, forecast.Class)
	applied, err := runMigrate(t, newMigrateCmd(url, second))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, forecast.Reason, applied.Reason, "the apply refuses it the same way")
	assert.Equal(t, forecast.Class, applied.Class)
	var created bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+".orders_other").Scan(&created))
	assert.False(t, created, "nothing was created")
}

// A partition of orders, an ordinary table, cannot be created: the dry run
// refuses it as the apply does, with the same verdict on orders, and
// neither creates the table. A parent that does not exist ends the dry run
// with the refusal exit too.
func TestMigrateAlterRefusesAPartitionOfATableThatIsNotPartitioned(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL
		)`, schema))
	require.NoError(t, err)
	create := fmt.Sprintf(`CREATE TABLE %[1]s.orders_2027
	    PARTITION OF %[1]s.orders
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	dry := newMigrateCmd(url, create)
	dry.DryRun = true
	forecast, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.OutcomeRefused, forecast.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, forecast.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, forecast.Class)
	assert.Equal(t, schema+".orders", forecast.Table)

	applied, err := runMigrate(t, newMigrateCmd(url, create))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, forecast, applied, "the apply refuses it with the dry run's verdict")
	var created bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+".orders_2027").Scan(&created))
	assert.False(t, created, "nothing was created")

	missing := newMigrateCmd(url, fmt.Sprintf(`CREATE TABLE %[1]s.items_2027
	    PARTITION OF %[1]s.items
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema))
	missing.DryRun = true
	_, err = runMigrate(t, missing)
	require.ErrorIs(t, err, verdict.ErrRefused, "a missing parent exits with the refusal code")
}

// The dry run refuses what the apply refuses before it reads the parent:
// an unqualified parent, which the online attach does not take, with the
// apply's verdict; and IF NOT EXISTS, which the gate refuses without a
// connection.
func TestMigrateAlterDryRunRefusesAPartitionTheOnlineCreateDoesNotTake(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL
		) PARTITION BY RANGE (day)`, schema))
	require.NoError(t, err)

	for name, sql := range map[string]string{
		"unqualified parent": fmt.Sprintf(`CREATE TABLE %[1]s.orders_2027
		    PARTITION OF orders
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema),
		"IF NOT EXISTS": fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s.orders_2027
		    PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema),
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newMigrateCmd(url, sql)
			cmd.DryRun = true
			v, err := runMigrate(t, cmd)
			require.ErrorIs(t, err, verdict.ErrRefused)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)

			applied, err := runMigrate(t, newMigrateCmd(url, sql))
			require.ErrorIs(t, err, verdict.ErrRefused)
			assert.Equal(t, v.Reason, applied.Reason, "the apply refuses it the same way")
			assert.Equal(t, v.Class, applied.Class)
		})
	}
}

// The partition key of names uses a nondeterministic collation, so no CHECK
// can prove a bound on it ahead of the attach. The dry run reads the parent
// as the run does and ends in the same refusal, a capability boundary,
// before anything is created.
func TestMigrateAlterDryRunRefusesAPartitionWhoseBoundTheAttachCannotProve(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE COLLATION %[1]s.ci (
		    provider = icu,
		    locale = 'und-u-ks-level2',
		    deterministic = false
		);
		CREATE TABLE %[1]s.names (
		    name text COLLATE %[1]s.ci NOT NULL
		) PARTITION BY RANGE (name)`, schema))
	require.NoError(t, err)
	create := fmt.Sprintf(`CREATE TABLE %[1]s.names_a
	    PARTITION OF %[1]s.names
	    FOR VALUES FROM ('a') TO ('b')`, schema)

	dry := newMigrateCmd(url, create)
	dry.DryRun = true
	forecast, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, forecast.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, forecast.Class)

	applied, err := runMigrate(t, newMigrateCmd(url, create))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, applied, forecast, "the dry run refuses it as the apply does")
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+".names_a").Scan(&exists))
	assert.False(t, exists)
}

// Creating a partition of orders, which has a DEFAULT partition, opens the
// online attach's write window on orders_default. Without
// --accept-default-write-window the dry run ends in the refusal the apply
// ends in, by design with its own cause, and neither creates the table.
// With the acknowledgement naming orders, the dry run plans the create as
// executing and records the accepted window, and the apply creates and
// attaches orders_2027.
func TestMigrateAlterCreatesAPartitionBesideADefaultPartitionOnlyOnceTheWindowIsAccepted(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT`, schema))
	require.NoError(t, err)
	exists := func(table string) bool {
		t.Helper()
		var found bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&found))
		return found
	}
	parent := schema + ".orders"
	create := fmt.Sprintf(`CREATE TABLE %[1]s.orders_2027
	    PARTITION OF %[1]s.orders
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	dry := newMigrateCmd(url, create)
	dry.DryRun = true
	forecast, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.OutcomeRefused, forecast.Outcome)
	assert.Equal(t, verdict.ClassByDesign, forecast.Class)
	assert.Equal(t, verdict.CauseDefaultWriteWindow, forecast.Cause)
	assert.Equal(t, parent, forecast.Table)
	applied, err := runMigrate(t, newMigrateCmd(url, create))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, applied, forecast, "the dry run reports the refusal the apply reports")
	assert.False(t, exists("orders_2027"), "neither creates the table")

	accepting := newMigrateCmd(url, create)
	accepting.AcceptDefaultWriteWindow = parent
	report := dryRunPlanOf(t, accepting)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineCreatePartition, report.Statements[0].Execution)
	assert.True(t, report.Statements[0].AcceptsDefaultWriteWindow, "the plan records the accepted window")
	assert.False(t, exists("orders_2027"), "the dry run creates nothing")

	run := newMigrateCmd(url, create)
	run.AcceptDefaultWriteWindow = parent
	v, err := runMigrate(t, run)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.True(t, exists("orders_2027"))
}

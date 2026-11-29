package migrate_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// SET NOT NULL on a column the table already holds NOT NULL is a no-op in
// PostgreSQL. The run reads that from the live catalog and runs nothing: no
// helper CHECK is added, nothing validates it by reading the table, and the
// verdict reports the change already converged with no step executed. The
// dry run, classified from the same facts, builds no sequence either.
func TestRunSetNotNullOnAColumnAlreadyNotNullRunsNothing(t *testing.T) {
	scans := &tableScans{}
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t), BeforeConnect: scans.watch})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	requireScansAreReported(t, pool, scans)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          bigint PRIMARY KEY,
			customer_id bigint NOT NULL
		);
		INSERT INTO %[1]s.orders SELECT g, g FROM generate_series(1, 1000) g`, schema))
	require.NoError(t, err)
	before := classRowVersion(t, pool, schema, "orders")
	sql := fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN customer_id SET NOT NULL`, schema)

	facts, err := migrate.LiveFacts(t.Context(), pool, parseOne(t, sql))
	require.NoError(t, err)
	plan, err := planner.Classify(sql, facts.Classifier)
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 1)
	assert.Equal(t, planner.ReasonMetadataOnly, plan.Decisions[0].Reason)
	assert.True(t, plan.Decisions[0].ProvenCatalogOnly)
	assert.Empty(t, plan.Decisions[0].SaferSQL, "the dry run plans no helper and no VALIDATE")

	scans.reset()
	v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, schema+".orders", v.Table)
	assert.Empty(t, v.ExecutedSQL, "no step ran")
	assert.False(t, v.Forced)
	assert.Empty(t, v.Code)
	assert.Empty(t, scans.of("orders"), "nothing read the table's rows")
	// The sequence's ADD CONSTRAINT and DROP CONSTRAINT each rewrite the
	// table's pg_class row to count its checks, so an unchanged row version
	// shows no helper was ever added.
	assert.Equal(t, before, classRowVersion(t, pool, schema, "orders"), "no helper CHECK was added and dropped")
	assert.False(t, constraintOnTable(t, pool, schema, "orders", "orders_customer_id_not_null_check"))
}

// Running nothing takes no lock either: a long reader holding the table
// does not hold the run up, where even the bare SET NOT NULL would queue for
// ACCESS EXCLUSIVE behind it and run out of its lock budget.
func TestRunSetNotNullOnAColumnAlreadyNotNullWaitsForNoReader(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          bigint PRIMARY KEY,
			customer_id bigint NOT NULL
		)`, schema))
	require.NoError(t, err)
	holdTransaction(t, pool, fmt.Sprintf(`LOCK TABLE %s.orders IN ACCESS SHARE MODE`, schema))
	opts := runOptions()
	opts.Budget.Brief.LockTimeout = 200 * time.Millisecond
	opts.Retry = executor.RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}

	v, err := migrate.Run(t.Context(), pool,
		parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN customer_id SET NOT NULL`, schema)), opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Empty(t, v.ExecutedSQL)
}

// A run of the online sequence stopped after its SET NOT NULL and before
// dropping its helper: the column is NOT NULL, and the validated helper is
// still on the table. The column is not done while the helper stands, so the
// same statement picks the sequence up at the helper rather than reporting
// nothing to run, and its last step drops the helper. Validating an already
// validated helper and setting NOT NULL on a NOT NULL column read no row.
func TestRunSetNotNullDropsTheHelperARunLeftAfterSettingNotNull(t *testing.T) {
	scans := &tableScans{}
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t), BeforeConnect: scans.watch})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	requireScansAreReported(t, pool, scans)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          bigint PRIMARY KEY,
			customer_id bigint
		);
		INSERT INTO %[1]s.orders SELECT g, g FROM generate_series(1, 1000) g;
		ALTER TABLE %[1]s.orders
			ADD CONSTRAINT orders_customer_id_not_null_check CHECK (customer_id IS NOT NULL) NOT VALID;
		ALTER TABLE %[1]s.orders VALIDATE CONSTRAINT orders_customer_id_not_null_check;
		ALTER TABLE %[1]s.orders ALTER COLUMN customer_id SET NOT NULL`, schema))
	require.NoError(t, err)

	scans.reset()
	v, err := migrate.Run(t.Context(), pool,
		parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN customer_id SET NOT NULL`, schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE "%s"."orders" VALIDATE CONSTRAINT "orders_customer_id_not_null_check"`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" ALTER COLUMN "customer_id" SET NOT NULL`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" DROP CONSTRAINT "orders_customer_id_not_null_check"`, schema),
	}, v.ExecutedSQL)
	assert.False(t, constraintOnTable(t, pool, schema, "orders", "orders_customer_id_not_null_check"), "the last step drops the helper")
	assert.True(t, columnNotNull(t, pool, schema, "orders", "customer_id"))
	assert.Empty(t, scans.of("orders"), "nothing read the table's rows")
}

// A run of the online sequence stopped after adding its helper and before
// SET NOT NULL, because its validation failed on a NULL row or the run was
// cancelled: the helper is on the table NOT VALID and the column still
// allows NULL. Once the NULL rows are fixed, the same statement picks the
// sequence up at the helper's validation instead of adding the helper again,
// which PostgreSQL would refuse as a duplicate.
func TestRunSetNotNullResumesAtTheHelperARunLeftBeforeSettingNotNull(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          bigint PRIMARY KEY,
			customer_id bigint
		);
		INSERT INTO %[1]s.orders SELECT g, g FROM generate_series(1, 1000) g;
		ALTER TABLE %[1]s.orders
			ADD CONSTRAINT orders_customer_id_not_null_check CHECK (customer_id IS NOT NULL) NOT VALID`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool,
		parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN customer_id SET NOT NULL`, schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE "%s"."orders" VALIDATE CONSTRAINT "orders_customer_id_not_null_check"`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" ALTER COLUMN "customer_id" SET NOT NULL`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" DROP CONSTRAINT "orders_customer_id_not_null_check"`, schema),
	}, v.ExecutedSQL)
	assert.False(t, constraintOnTable(t, pool, schema, "orders", "orders_customer_id_not_null_check"), "the last step drops the helper")
	assert.True(t, columnNotNull(t, pool, schema, "orders", "customer_id"))
}

// A desired file that makes a column NOT NULL, applied to a table where an
// earlier run of the online sequence stopped after adding its helper: the
// plan starts at the helper's validation, and running that plan classifies
// the statement again from the same live helper, so it runs the planned
// steps instead of adding the helper again. The table converges, and a
// second run plans nothing: a column already NOT NULL is not diffed.
func TestRunDesiredSetNotNullResumesAtTheHelperARunLeft(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          bigint PRIMARY KEY,
			customer_id bigint
		);
		INSERT INTO %[1]s.orders SELECT g, g FROM generate_series(1, 1000) g;
		ALTER TABLE %[1]s.orders
			ADD CONSTRAINT orders_customer_id_not_null_check CHECK (customer_id IS NOT NULL) NOT VALID`, schema))
	require.NoError(t, err)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, `
		CREATE TABLE orders (
			id          bigint PRIMARY KEY,
			customer_id bigint NOT NULL
		);`)}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE "%s"."orders" VALIDATE CONSTRAINT "orders_customer_id_not_null_check"`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" ALTER COLUMN "customer_id" SET NOT NULL`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."orders" DROP CONSTRAINT "orders_customer_id_not_null_check"`, schema),
	}, res.Verdicts[0].ExecutedSQL)
	assert.False(t, constraintOnTable(t, pool, schema, "orders", "orders_customer_id_not_null_check"))
	assert.True(t, columnNotNull(t, pool, schema, "orders", "customer_id"))

	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Empty(t, res.Plan.Statements, "a column already NOT NULL plans no statement")
}

// classRowVersion is the transaction ID that last wrote schema.table's
// pg_class row, which every ALTER TABLE that changes the row moves.
func classRowVersion(t *testing.T, pool *pgxpool.Pool, schema, table string) string {
	t.Helper()
	var xmin string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT xmin::text FROM pg_catalog.pg_class WHERE oid = ($1 || '.' || $2)::regclass`, schema, table).Scan(&xmin))
	return xmin
}

func constraintOnTable(t *testing.T, pool *pgxpool.Pool, schema, table, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT FROM pg_catalog.pg_constraint
		 WHERE conrelid = ($1 || '.' || $2)::regclass AND conname = $3)`, schema, table, name).Scan(&exists))
	return exists
}

func columnNotNull(t *testing.T, pool *pgxpool.Pool, schema, table, column string) bool {
	t.Helper()
	var notNull bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT attnotnull FROM pg_catalog.pg_attribute
		 WHERE attrelid = ($1 || '.' || $2)::regclass AND attname = $3`, schema, table, column).Scan(&notNull))
	return notNull
}

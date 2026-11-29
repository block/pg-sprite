package migrate_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// regionKeysDesired is the desired file for a list-partitioned orders table
// with a unique index on (a, region); include is appended to the index, so
// one file can add or remove an INCLUDE clause. The partitions are not part
// of the file.
func regionKeysDesired(include string) string {
	return `CREATE TABLE orders (
    a integer NOT NULL,
    region text NOT NULL,
    b integer
) PARTITION BY LIST (region);
CREATE UNIQUE INDEX orders_a_region_uq ON orders (a, region)` + include + `;`
}

// seedRegionKeys creates the orders table regionKeysDesired("") describes,
// with three partitions and rows in each, in a database of its own: the
// partitioned index build runs CREATE INDEX CONCURRENTLY on every partition,
// which waits for every older snapshot in the database. It returns the
// pool, the database URL, and the schema.
func seedRegionKeys(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			a integer NOT NULL,
			region text NOT NULL,
			b integer
		) PARTITION BY LIST (region);
		CREATE TABLE %[1]s.orders_us PARTITION OF %[1]s.orders FOR VALUES IN ('us');
		CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders FOR VALUES IN ('eu');
		CREATE TABLE %[1]s.orders_ap PARTITION OF %[1]s.orders FOR VALUES IN ('ap');
		INSERT INTO %[1]s.orders
			SELECT g, r, g FROM generate_series(1, 100) g, unnest(ARRAY['us', 'eu', 'ap']) r;
		CREATE UNIQUE INDEX orders_a_region_uq ON %[1]s.orders (a, region);`, schema))
	require.NoError(t, err)
	return pool, url, schema
}

// reviewRegionKeysReplacement derives the plan an operator reviews for the
// desired file and checks it replaces the index in the safe order: the new
// definition built under orders_a_region_uq_new as the partitioned index
// build, then the old index's blocking drop, then the rename.
func reviewRegionKeysReplacement(t *testing.T, pool *pgxpool.Pool, schema, include string) plan.Report {
	t.Helper()
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, regionKeysDesired(include))})
	require.NoError(t, err)
	require.Len(t, report.Statements, 3)
	build, drop, rename := report.Statements[0], report.Statements[1], report.Statements[2]
	assert.Equal(t, fmt.Sprintf("CREATE UNIQUE INDEX orders_a_region_uq_new ON ONLY %s.orders USING btree (a, region)%s", schema, include), build.SQL)
	assert.Equal(t, planner.ExecutionPartitionedIndexBuild, build.Execution)
	assert.Equal(t, fmt.Sprintf("DROP INDEX %s.orders_a_region_uq", schema), drop.SQL)
	assert.Equal(t, router.DispositionRefuse, drop.Disposition)
	assert.Equal(t, planner.ExecutionBlockingIndexDrop, drop.Execution)
	require.NotNil(t, drop.Drops)
	assert.Equal(t, schemadiff.DroppedIndex, drop.Drops.Kind)
	assert.Equal(t, fmt.Sprintf("ALTER INDEX %s.orders_a_region_uq_new RENAME TO orders_a_region_uq", schema), rename.SQL)
	return report
}

// partitionIndexNames lists the names of the indexes on the orders
// partitions, sorted.
func partitionIndexNames(t *testing.T, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(),
		`SELECT indexname FROM pg_indexes WHERE schemaname = $1 AND tablename <> 'orders' ORDER BY indexname`, schema)
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

// A unique index on a partitioned table whose definition changes is
// replaced without ever leaving the table without it. The plan builds the
// new definition under a temporary name while the old index keeps rejecting
// duplicates, and drops the old index only after the build is valid. That
// drop is the one blocking step, so a run that does not accept it executes
// nothing, not even the build. A run that accepts it converges, and the
// partition indexes take the index's own name with it, so the same index
// can be replaced again.
func TestRunDesiredReplacesAPartitionedUniqueIndexBeforeDroppingIt(t *testing.T) {
	pool, url, schema := seedRegionKeys(t)
	table := schema + ".orders"
	opts := blockingDropOptions()
	opts.Connection = dbconn.Config{URL: url}

	report := reviewRegionKeysReplacement(t, pool, schema, " INCLUDE (b)")

	refused, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:  schema,
		Desired: parseDesired(t, regionKeysDesired(" INCLUDE (b)")),
	}, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, refused.Outcome, refused.Detail)
	assert.Empty(t, refused.Verdicts, "a run that does not accept the drop builds nothing")
	assert.NotContains(t, partitionIndexNames(t, pool, schema), "orders_a_region_uq_new")

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, regionKeysDesired(" INCLUDE (b)")),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
		AcceptBlocking:      table,
	}, opts)
	require.NoError(t, err, res.Detail)
	require.NotNil(t, res.Convergence)
	assert.Equal(t, migrate.ConvergenceVerified, res.Convergence.Status)

	var def string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_get_indexdef(to_regclass($1))`, schema+".orders_a_region_uq").Scan(&def))
	assert.Contains(t, def, "UNIQUE INDEX orders_a_region_uq ON ONLY")
	assert.Contains(t, def, "INCLUDE (b)")
	names := partitionIndexNames(t, pool, schema)
	require.Len(t, names, 3, "one index per partition")
	for _, name := range names {
		assert.True(t, strings.HasPrefix(name, "orders_a_region_uq_p"), "partition index %s carries the index's own name", name)
	}
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.orders VALUES (1, 'us', 0)`, schema))
	require.Error(t, err, "the replaced index rejects a duplicate key")

	again, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, regionKeysDesired(" INCLUDE (b)"))})
	require.NoError(t, err)
	assert.Empty(t, again.Statements, "the table converged")

	back := reviewRegionKeysReplacement(t, pool, schema, "")
	res, err = migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, regionKeysDesired("")),
		ExpectedFingerprint: back.Fingerprint,
		AllowDestructive:    table,
		AcceptBlocking:      table,
	}, opts)
	require.NoError(t, err, res.Detail)
	require.NotNil(t, res.Convergence)
	assert.Equal(t, migrate.ConvergenceVerified, res.Convergence.Status, "the same index is replaced a second time")
}

// A unique constraint on a partitioned table that the file declares as a
// unique index of its name is replaced without ever leaving the key
// unguarded: the index is built under a temporary name while the constraint
// keeps rejecting duplicates, the constraint is dropped once the build is
// valid, and the build takes the constraint's name with its partition
// indexes.
func TestRunDesiredReplacesAPartitionedUniqueConstraintWithAnIndex(t *testing.T) {
	pool, url, schema := seedRegionKeys(t)
	table := schema + ".orders"
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		DROP INDEX %[1]s.orders_a_region_uq;
		ALTER TABLE %[1]s.orders ADD CONSTRAINT orders_a_region_uq UNIQUE (a, region)`, schema))
	require.NoError(t, err)
	opts := blockingDropOptions()
	opts.Connection = dbconn.Config{URL: url}
	desired := parseDesired(t, regionKeysDesired(" INCLUDE (b)"))

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: desired})
	require.NoError(t, err)
	require.Len(t, report.Statements, 3)
	build, drop, rename := report.Statements[0], report.Statements[1], report.Statements[2]
	assert.Equal(t, fmt.Sprintf("CREATE UNIQUE INDEX orders_a_region_uq_new ON ONLY %s.orders USING btree (a, region) INCLUDE (b)", schema), build.SQL)
	assert.Equal(t, planner.ExecutionPartitionedIndexBuild, build.Execution)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.orders DROP CONSTRAINT orders_a_region_uq", schema), drop.SQL)
	require.NotNil(t, drop.Drops)
	assert.Equal(t, schemadiff.DroppedConstraint, drop.Drops.Kind)
	assert.Equal(t, fmt.Sprintf("ALTER INDEX %s.orders_a_region_uq_new RENAME TO orders_a_region_uq", schema), rename.SQL)

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             desired,
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
		AcceptBlocking:      table,
	}, opts)
	require.NoError(t, err, res.Detail)
	require.NotNil(t, res.Convergence, res.Detail)
	assert.Equal(t, migrate.ConvergenceVerified, res.Convergence.Status)

	var constraints int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_constraint WHERE conrelid = to_regclass($1) AND contype IN ('p', 'u')`, table).Scan(&constraints))
	assert.Zero(t, constraints, "the unique constraint is gone")
	var def string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_get_indexdef(to_regclass($1))`, schema+".orders_a_region_uq").Scan(&def))
	assert.Contains(t, def, "UNIQUE INDEX orders_a_region_uq ON ONLY")
	assert.Contains(t, def, "INCLUDE (b)")
	names := partitionIndexNames(t, pool, schema)
	require.Len(t, names, 3, "one index per partition")
	for _, name := range names {
		assert.True(t, strings.HasPrefix(name, "orders_a_region_uq_p"), "partition index %s carries the index's own name", name)
	}
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.orders VALUES (1, 'us', 0)`, schema))
	require.Error(t, err, "the index rejects a duplicate key")
}

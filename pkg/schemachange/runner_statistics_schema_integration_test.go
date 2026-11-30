package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here carry a table whose extended-statistics object lives in
// another schema than the table. CREATE STATISTICS without a schema puts
// the object in the first schema of the search_path, not in its table's,
// so an application that keeps its tables in their own schema and creates
// statistics unqualified ends up with exactly this. LIKE … INCLUDING ALL
// copies the object into the shadow's schema, so the swap moves the copy
// into the source object's schema before giving it the source's name, and
// renames the retained source's object to its derived old name in that
// same schema.

// qualifiedStatistics lists the extended-statistics objects on schema.table
// as schema-qualified names, sorted.
func qualifiedStatistics(t *testing.T, pool *pgxpool.Pool, schema, table string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT sn.nspname || '.' || s.stxname
		FROM pg_statistic_ext s
		JOIN pg_namespace sn ON sn.oid = s.stxnamespace
		JOIN pg_class c ON c.oid = s.stxrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
		ORDER BY 1`, schema, table)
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

// createOrdersWithForeignStatistics creates the orders table in the
// fixture's schema with one statistics object beside it and one created
// unqualified with another schema first on the search_path, which is
// where the server puts it. It returns that other schema.
func (f runnerFixture) createOrdersWithForeignStatistics(t *testing.T) string {
	t.Helper()
	f.createOrders(t)
	elsewhere := testutil.NewSchema(t, f.pool)
	testutil.ExecInSchema(t, f.pool, elsewhere, `
		CREATE STATISTICS orders_stats (ndistinct)
		ON qty, note
		FROM `+f.schema+`.orders`)
	require.ElementsMatch(t, []string{
		elsewhere + ".orders_stats",
		f.schema + ".orders_qty_sku_stat",
	}, qualifiedStatistics(t, f.pool, f.schema, "orders"), "the unqualified object landed in the other schema")
	return elsewhere
}

// A quiesced (write-fenced) retype of a table whose statistics object lives
// in another schema reaches done. The live table carries the object under
// its own name in its own schema, the retained old table carries the
// source's object under the derived old name in that same schema, and a
// resume's inspection pairs the two there.
func TestRunnerCarriesAStatisticsObjectInAnotherSchemaThroughAQuiescedRetype(t *testing.T) {
	f := newRunnerFixture(t)
	elsewhere := f.createOrdersWithForeignStatistics(t)

	result, err := f.run(t, "orders", `ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint`, schemachange.RunOptions{KeepOld: true})
	require.NoError(t, err)

	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
	assert.ElementsMatch(t, []string{
		elsewhere + ".orders_stats",
		f.schema + ".orders_qty_sku_stat",
	}, qualifiedStatistics(t, f.pool, f.schema, "orders"), "the live table's objects keep their names and their schemas")
	old := schemachange.OldName(f.schema, "orders")
	assert.ElementsMatch(t, []string{
		elsewhere + "." + schemachange.OldDependentName(f.schema, "orders", "orders_stats"),
		f.schema + "." + schemachange.OldDependentName(f.schema, "orders", "orders_qty_sku_stat"),
	}, qualifiedStatistics(t, f.pool, f.schema, old), "the retained source's objects take their derived old names where they live")

	lock := f.lock(t, "orders")
	inspected, err := schemachange.InspectSwapped(t.Context(), f.pool, lock, result.Shadow, schemachange.Options{})
	require.NoError(t, err)
	assert.Equal(t, schemachange.DependentPairing{
		Pairs: []schemachange.DependentPair{
			{Kind: schemachange.DependentStatistics, Schema: f.schema, SourceName: "orders_qty_sku_stat"},
			{Kind: schemachange.DependentStatistics, Schema: elsewhere, SourceName: "orders_stats"},
		},
		UnpairedSource: []string{},
		UnpairedShadow: []string{},
	}, inspected.Statistics(), "an inspection after the swap pairs each object with its old partner in its own schema")
}

// Without KeepOld the run drops the retained source, and the old object in
// the other schema goes with it: a statistics object depends on its table
// wherever it lives, so the other schema keeps only the live table's.
func TestRunnerDropsTheOldStatisticsObjectInAnotherSchemaWithTheOldTable(t *testing.T) {
	f := newRunnerFixture(t)
	elsewhere := f.createOrdersWithForeignStatistics(t)

	result, err := f.run(t, "orders", `ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint`, schemachange.RunOptions{})
	require.NoError(t, err)

	assert.True(t, result.OldTableDropped)
	assert.ElementsMatch(t, []string{
		elsewhere + ".orders_stats",
		f.schema + ".orders_qty_sku_stat",
	}, qualifiedStatistics(t, f.pool, f.schema, "orders"))
	var inElsewhere []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT coalesce(array_agg(s.stxname ORDER BY s.stxname), '{}')
		FROM pg_statistic_ext s
		JOIN pg_namespace n ON n.oid = s.stxnamespace
		WHERE n.nspname = $1`, elsewhere).Scan(&inElsewhere))
	assert.Equal(t, []string{"orders_stats"}, inElsewhere, "the old table's object was dropped with it")
}

// A live (decoding) run carries a statistics object in another schema the
// same way: the swap is the same transaction whichever way the shadow was
// kept up to date.
func TestRunnerCarriesAStatisticsObjectInAnotherSchemaThroughALiveRun(t *testing.T) {
	f := newDecodingFixture(t, 2500)
	elsewhere := testutil.NewSchema(t, f.pool)
	testutil.ExecInSchema(t, f.pool, elsewhere, `
		CREATE STATISTICS workload_stats (ndistinct)
		ON uniq, label
		FROM `+f.table.Qualified())

	result, err := f.runLive(t, schemachange.RunOptions{})
	require.NoError(t, err)

	f.assertLiveDone(t, result)
	assert.Equal(t, []string{elsewhere + ".workload_stats"}, qualifiedStatistics(t, f.pool, f.table.Schema, f.table.Table),
		"the live table's object keeps its name and its schema")
	old := schemachange.OldName(f.table.Schema, f.table.Table)
	assert.Equal(t, []string{elsewhere + "." + schemachange.OldDependentName(f.table.Schema, f.table.Table, "workload_stats")},
		qualifiedStatistics(t, f.pool, f.table.Schema, old), "the kept old table's object takes its derived old name where it lives")
}

package migrate_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The engine role owns app.orders, and the table's statistics object
// stats.orders_stats lives in a schema where the role has USAGE but not
// CREATE. The swap renames that object and moves the new table's copy of
// it into stats, and PostgreSQL needs CREATE on stats for both, so without
// the grant the swap would roll back after the whole copy. The copy-and-swap
// preflight refuses the retype up front instead, with the privilege refusal
// naming stats and the grant, and creates nothing: no shadow table and no
// checkpoint row. Once the grant the refusal names is applied, the same
// retype runs to completion and the object keeps its name and schema.
func TestCopyAndSwapRefusesAStatisticsObjectInASchemaWithoutCreateAtPreflight(t *testing.T) {
	admin, dbURL, engine, enginePool := statisticsOutsideTableSchema(t)
	retype := parseOne(t, "ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint")
	opts := copySwapRunOptions(withUser(t, dbURL, engine, statisticsEnginePassword), "app.orders")

	v, err := migrate.Run(t.Context(), enginePool, retype, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	grant := `GRANT CREATE ON SCHEMA "stats" TO ` + pgx.Identifier{engine}.Sanitize()
	assert.Contains(t, v.Detail, `has_schema_privilege(`+engine+`, stats, 'CREATE')`)
	assert.Contains(t, v.Detail, grant)
	var shadowExists bool
	require.NoError(t, admin.QueryRow(t.Context(),
		`SELECT to_regclass($1) IS NOT NULL`,
		pgx.Identifier{"app", schemachange.ShadowName("app", "orders")}.Sanitize()).Scan(&shadowExists))
	assert.False(t, shadowExists, "no shadow table was built")
	assert.False(t, hasEngineSchema(t, dbURL), "no checkpoint row was written")
	assert.Equal(t, "integer", ordersQtyType(t, admin), "the source is untouched")

	_, err = admin.Exec(t.Context(), grant)
	require.NoError(t, err)
	v, err = migrate.Run(t.Context(), enginePool, retype, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, "bigint", ordersQtyType(t, admin))
	var statistics []string
	require.NoError(t, admin.QueryRow(t.Context(), `
		SELECT array_agg(sn.nspname || '.' || s.stxname ORDER BY 1)
		FROM pg_statistic_ext s
		JOIN pg_namespace sn ON sn.oid = s.stxnamespace
		WHERE s.stxrelid = 'app.orders'::regclass`).Scan(&statistics))
	assert.Equal(t, []string{"stats.orders_stats"}, statistics, "the new table's object keeps its name in its own schema")
}

// statisticsEnginePassword is the engine role's password in
// statisticsOutsideTableSchema.
const statisticsEnginePassword = "statistics-engine-password"

// statisticsOutsideTableSchema creates a database holding app.orders,
// owned by a new login engine role that may create in app and in the
// database (for the engine's own schema), and the statistics object
// stats.orders_stats on it, owned by the engine role, in a schema where
// the role has USAGE only. It returns the admin's pool, the database's
// URL, the engine role, and a pool connected as it.
func statisticsOutsideTableSchema(t *testing.T) (*pgxpool.Pool, string, string, *pgxpool.Pool) {
	t.Helper()
	dbURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	engine := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+statisticsEnginePassword+"'")
	t.Cleanup(func() {
		// The role owns the table and the engine's schema by then; its
		// drop needs nothing left behind. Cleanups run in reverse, so this
		// runs before the drop.
		_, err := admin.Exec(context.WithoutCancel(t.Context()),
			"DROP OWNED BY "+pgx.Identifier{engine}.Sanitize())
		assert.NoError(t, err)
	})
	// The admin connection is not a superuser on every fixture, so OWNER TO
	// needs the admin to be a member of the new owner and the new owner to
	// hold CREATE on the object's schema; the engine role holds CREATE on
	// stats only while the object is handed to it. The grantee is spelled
	// by name: the Supabase image crashes on GRANT ... TO CURRENT_USER.
	var adminRole string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	_, err = admin.Exec(t.Context(), fmt.Sprintf(`
		GRANT %[1]s TO %[2]s;
		GRANT CREATE ON DATABASE %[3]s TO %[1]s;
		CREATE SCHEMA app;
		GRANT USAGE, CREATE ON SCHEMA app TO %[1]s;
		CREATE SCHEMA stats;
		GRANT USAGE, CREATE ON SCHEMA stats TO %[1]s;
		CREATE TABLE app.orders (
		    id  bigint PRIMARY KEY,
		    qty integer NOT NULL,
		    sku text NOT NULL
		);
		INSERT INTO app.orders (id, qty, sku)
		SELECT g, g %% 7, 'sku-' || (g %% 13) FROM generate_series(1, 200) g;
		ALTER TABLE app.orders OWNER TO %[1]s;
		CREATE STATISTICS stats.orders_stats (ndistinct)
		ON qty, sku
		FROM app.orders;
		ALTER STATISTICS stats.orders_stats OWNER TO %[1]s;
		REVOKE CREATE ON SCHEMA stats FROM %[1]s`,
		pgx.Identifier{engine}.Sanitize(), pgx.Identifier{adminRole}.Sanitize(),
		pgx.Identifier{databaseName(t, dbURL)}.Sanitize()))
	require.NoError(t, err)
	enginePool, err := dbconn.NewPool(t.Context(), dbconn.Config{
		URL:           withUser(t, dbURL, engine, statisticsEnginePassword),
		MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{}),
	})
	require.NoError(t, err)
	t.Cleanup(enginePool.Close)
	return admin, dbURL, engine, enginePool
}

// ordersQtyType reads the declared type of app.orders.qty.
func ordersQtyType(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT data_type
		FROM information_schema.columns
		WHERE table_schema = 'app' AND table_name = 'orders' AND column_name = 'qty'`).Scan(&typ))
	return typ
}

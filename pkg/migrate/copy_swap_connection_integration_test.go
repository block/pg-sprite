package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// twoDatabases is a pool on one throwaway database and the URL of a second
// on the same server, for a run whose route connection is wired to the
// wrong database. Both databases start empty, so an engine schema in
// either one is proof the run touched it.
type twoDatabases struct {
	pool     *pgxpool.Pool
	poolURL  string
	otherURL string
}

func newTwoDatabases(t *testing.T) twoDatabases {
	t.Helper()
	serverURL := testutil.StartPostgres(t)
	poolURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: poolURL, MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{})})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return twoDatabases{pool: pool, poolURL: poolURL, otherURL: testutil.NewDatabase(t, serverURL)}
}

// createOrders creates the table every run here retypes, in the pool's
// database, and returns its schema.
func (d twoDatabases) createOrders(t *testing.T) string {
	t.Helper()
	schema := testutil.NewSchema(t, d.pool)
	_, err := d.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id  int PRIMARY KEY,
			qty integer NOT NULL
		)`, schema))
	require.NoError(t, err)
	_, err = d.pool.Exec(t.Context(), fmt.Sprintf(`
		INSERT INTO %s.orders (id, qty)
		SELECT g, g FROM generate_series(1, 100) g`, schema))
	require.NoError(t, err)
	return schema
}

// hasEngineSchema reports whether the database at url carries the engine's
// schema, which the route creates for its checkpoint row before any other
// work.
func hasEngineSchema(t *testing.T, url string) bool {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, preflight.EngineSchema).Scan(&exists))
	return exists
}

// columnType reads the declared type of orders.id in the pool's database.
func (d twoDatabases) columnType(t *testing.T, schema string) string {
	t.Helper()
	var typ string
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'id'`, schema).Scan(&typ))
	return typ
}

// A route connection that reaches another database than the pool is a
// wiring mistake, and the route says so before it does anything: Run
// returns the typed mismatch naming both databases and no verdict, and
// neither database carries the engine schema afterwards. Were the run let
// through, its table lock would be an advisory lock in the other database,
// which does not keep a second run wired to the pool's database off the
// table. The same statement with the connection on the pool's database is the
// control: it runs to the copy-and-swap outcome.
func TestCopyAndSwapRefusesAConnectionOnAnotherDatabase(t *testing.T) {
	d := newTwoDatabases(t)
	schema := d.createOrders(t)
	st := parseOne(t, fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN id TYPE bigint", schema))

	opts := copySwapRunOptions(d.otherURL, schema+".orders")
	v, err := migrate.Run(t.Context(), d.pool, st, opts)
	var mismatch *migrate.CopySwapConnectionMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Zero(t, v, "nothing was executed, so there is no verdict")
	assert.Equal(t, mismatch.PoolCluster, mismatch.ConnectionCluster, "both databases are on the test server")
	assert.NotEqual(t, mismatch.PoolDatabase, mismatch.ConnectionDatabase)
	assert.Equal(t, "integer", d.columnType(t, schema), "the source is untouched")
	assert.False(t, hasEngineSchema(t, d.poolURL), "no checkpoint row was written in the pool's database")
	assert.False(t, hasEngineSchema(t, d.otherURL), "nothing was written through the connection either")

	v, err = migrate.Run(t.Context(), d.pool, st, copySwapRunOptions(d.poolURL, schema+".orders"))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.Equal(t, "bigint", d.columnType(t, schema))
}

// Desired-state admission reads the same proof before the plan's first
// statement: a plan that routes a retype through copy-and-swap with the
// connection on another database stops as a failed result carrying the
// plan and no verdict, and the native ADD COLUMN ahead of the retype never
// runs.
func TestRunDesiredRefusesAConnectionOnAnotherDatabase(t *testing.T) {
	d := newTwoDatabases(t)
	schema := d.createOrders(t)

	res, err := migrate.RunDesired(t.Context(), d.pool, migrate.DesiredRequest{
		Schema: schema,
		Desired: parseDesired(t, `CREATE TABLE orders (
			id   bigint PRIMARY KEY,
			qty  integer NOT NULL,
			note text
		)`),
	}, desiredCopySwapOptions(d.otherURL))
	var mismatch *migrate.CopySwapConnectionMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, mismatch.PoolCluster, mismatch.ConnectionCluster, "both databases are on the test server")
	assert.NotEqual(t, mismatch.PoolDatabase, mismatch.ConnectionDatabase)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	assert.Empty(t, res.Reason, "a stop is not a refusal")
	assert.NotEmpty(t, res.Plan.Statements, "the stop carries the plan it did not run")
	assert.Empty(t, res.Verdicts, "no statement was attempted")
	assert.Equal(t, "integer", d.columnType(t, schema))
	var hasNote bool
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'note')`, schema).Scan(&hasNote))
	assert.False(t, hasNote, "the native statement ahead of the retype did not run")
	assert.False(t, hasEngineSchema(t, d.poolURL))
}

// A connection on a database of the pool's name but on another cluster is
// the same wiring mistake: the database names agree, so only the clusters'
// system identifiers tell the two apart. The second server is a container
// of its own, since StartPostgres may hand back the one shared server.
func TestCopyAndSwapRefusesADatabaseOfTheSameNameOnAnotherCluster(t *testing.T) {
	d := newTwoDatabases(t)
	schema := d.createOrders(t)
	name := databaseName(t, d.poolURL)
	otherServer := testutil.StartPostgresWithSettings(t)
	admin, err := pgxpool.New(t.Context(), otherServer)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	_, err = admin.Exec(t.Context(), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	require.NoError(t, err)
	sameName := withDatabase(t, otherServer, name)

	v, err := migrate.Run(t.Context(), d.pool,
		parseOne(t, fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN id TYPE bigint", schema)),
		copySwapRunOptions(sameName, schema+".orders"))
	var mismatch *migrate.CopySwapConnectionMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Zero(t, v, "nothing was executed, so there is no verdict")
	assert.Equal(t, name, mismatch.PoolDatabase)
	assert.Equal(t, name, mismatch.ConnectionDatabase)
	assert.NotEqual(t, mismatch.PoolCluster, mismatch.ConnectionCluster, "two servers, two system identifiers")
	assert.Equal(t, "integer", d.columnType(t, schema), "the source is untouched")
	assert.False(t, hasEngineSchema(t, d.poolURL), "no checkpoint row was written in the pool's database")
	assert.False(t, hasEngineSchema(t, sameName), "nothing was written through the connection either")
}

// A connection that cannot be opened proves nothing about where the route's
// sessions would land, so both front doors stop before anything runs: no
// verdict from Run, no statement attempted by RunDesired, and the error is
// not the mismatch, since there is no second identity to compare.
func TestCopyAndSwapStopsWhenTheConnectionCannotBeOpened(t *testing.T) {
	d := newTwoDatabases(t)
	schema := d.createOrders(t)
	missing := withDatabase(t, d.poolURL, "no_such_database")

	assertStopsBeforeAnyStatement(t, d, d.pool, schema, copySwapRunOptions(missing, schema+".orders"))
}

// The identity is read with pg_control_system(), which the server grants to
// PUBLIC; revoked in the pool's database, a role without it cannot be
// identified. Whichever side that role is on, the check fails closed: the
// run stops before anything executes rather than assuming the two sides
// agree. The superuser on the other side keeps its access.
func TestCopyAndSwapStopsWhenEitherSideCannotBeIdentified(t *testing.T) {
	d := newTwoDatabases(t)
	schema := d.createOrders(t)
	_, err := d.pool.Exec(t.Context(), `
		REVOKE EXECUTE ON FUNCTION pg_catalog.pg_control_system()
		FROM PUBLIC`)
	require.NoError(t, err)
	role := testutil.NewRole(t, d.pool, "LOGIN PASSWORD 'unidentified'")
	// A session that does not own the function, as on a managed server whose
	// test user is not superuser, revokes nothing and is only warned, so the
	// role can still be identified and there is nothing to test.
	var identifiable bool
	require.NoError(t, d.pool.QueryRow(t.Context(), `
		SELECT pg_catalog.has_function_privilege($1, 'pg_catalog.pg_control_system()', 'EXECUTE')`,
		role).Scan(&identifiable))
	if identifiable {
		t.Skip("this session cannot revoke pg_control_system() from PUBLIC")
	}
	t.Cleanup(func() {
		// The role owns the table by then; its drop needs nothing left
		// behind. Cleanups run in reverse, so this runs before the drop.
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()),
			"DROP OWNED BY "+pgx.Identifier{role}.Sanitize())
		assert.NoError(t, err)
	})
	// The role owns the table and may create the scratch schema desired
	// planning reads into, so planning gets as far as the check.
	_, err = d.pool.Exec(t.Context(), fmt.Sprintf(`
		GRANT CREATE ON DATABASE %s
		TO %s`, pgx.Identifier{databaseName(t, d.poolURL)}.Sanitize(), pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	_, err = d.pool.Exec(t.Context(), fmt.Sprintf(`
		GRANT USAGE ON SCHEMA %s
		TO %s`, schema, pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	_, err = d.pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %s.orders
		OWNER TO %s`, schema, pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	roleURL := withUser(t, d.poolURL, role, "unidentified")

	t.Run("the connection", func(t *testing.T) {
		assertPermissionDenied(t, assertStopsBeforeAnyStatement(t, d, d.pool, schema, copySwapRunOptions(roleURL, schema+".orders")))
	})

	t.Run("the pool", func(t *testing.T) {
		rolePool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: roleURL})
		require.NoError(t, err)
		t.Cleanup(rolePool.Close)
		assertPermissionDenied(t, assertStopsBeforeAnyStatement(t, d, rolePool, schema, copySwapRunOptions(d.poolURL, schema+".orders")))
	})
}

// assertPermissionDenied asserts that each front door's error carries the
// server's refusal of the identity read, SQLSTATE 42501, which the engine
// role guide tells an operator to expect.
func assertPermissionDenied(t *testing.T, errs []error) {
	t.Helper()
	for _, err := range errs {
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the server's refusal is reachable from the error: %v", err)
		assert.Equal(t, "42501", pgErr.Code)
	}
}

// leastPrivilegeEnginePassword is the engine role's password in
// TestCopyAndSwapIdentifiesBothSidesAsALeastPrivilegeEngineRole.
const leastPrivilegeEnginePassword = "least-privilege-engine-password"

// The identity check reads pg_control_system() on both sides, and every
// supported major lets PUBLIC execute it, so an engine role provisioned with
// only the grants docs/engine-role.md lists for a fenced copy-and-swap passes
// it with no extra grant: no superuser, no pg_monitor, no EXECUTE granted on
// the function. The role is a member of the table's owner, which holds USAGE
// and CREATE on app, and has CREATE on the database for the engine's schema
// and the scratch schema. With the pool and the route connection both logged
// in as that role, the retype runs to the copy-and-swap outcome.
func TestCopyAndSwapIdentifiesBothSidesAsALeastPrivilegeEngineRole(t *testing.T) {
	dbURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	owner := testutil.NewRole(t, admin, "NOLOGIN")
	engine := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+leastPrivilegeEnginePassword+"'")
	t.Cleanup(func() {
		// The owner owns the table and the engine the engine's schema by
		// then; the roles' drops need nothing left behind. Cleanups run in
		// reverse, so this runs before the drops.
		_, err := admin.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(
			"DROP OWNED BY %s, %s", pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engine}.Sanitize()))
		assert.NoError(t, err)
	})
	// The admin connection is not a superuser on every fixture, so OWNER TO
	// needs the admin to be a member of the owner, and the cleanup's DROP
	// OWNED needs it to be a member of the engine role too, which gives the
	// engine role nothing. The grantee is spelled by name: the Supabase
	// image crashes on GRANT ... TO CURRENT_USER.
	var adminRole string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	_, err = admin.Exec(t.Context(), fmt.Sprintf(`
		GRANT %[1]s TO %[2]s;
		GRANT %[3]s TO %[2]s;
		GRANT %[1]s TO %[3]s;
		GRANT CREATE ON DATABASE %[4]s TO %[3]s;
		CREATE SCHEMA app;
		GRANT USAGE, CREATE ON SCHEMA app TO %[1]s;
		CREATE TABLE app.orders (
		    id  int PRIMARY KEY,
		    qty integer NOT NULL
		);
		INSERT INTO app.orders (id, qty)
		SELECT g, g FROM generate_series(1, 100) g;
		ALTER TABLE app.orders OWNER TO %[1]s`,
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{adminRole}.Sanitize(),
		pgx.Identifier{engine}.Sanitize(), pgx.Identifier{databaseName(t, dbURL)}.Sanitize()))
	require.NoError(t, err)

	// PUBLIC may execute the function, through the server's default ACL or
	// an explicit grant, and the role reaches it through PUBLIC alone.
	var publicExecute, superuser, monitor, canExecute bool
	require.NoError(t, admin.QueryRow(t.Context(), `
		SELECT p.proacl IS NULL
		       OR EXISTS (SELECT 1 FROM pg_catalog.aclexplode(p.proacl) a
		                  WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE'),
		       r.rolsuper,
		       pg_catalog.pg_has_role(r.rolname, 'pg_monitor', 'MEMBER'),
		       pg_catalog.has_function_privilege(r.rolname, 'pg_catalog.pg_control_system()', 'EXECUTE')
		FROM pg_catalog.pg_proc p, pg_catalog.pg_roles r
		WHERE p.oid = 'pg_catalog.pg_control_system()'::pg_catalog.regprocedure
		  AND r.rolname = $1`, engine).Scan(&publicExecute, &superuser, &monitor, &canExecute))
	assert.True(t, publicExecute, "PUBLIC may execute pg_control_system()")
	assert.False(t, superuser, "the engine role is not a superuser")
	assert.False(t, monitor, "the engine role is not a member of pg_monitor")
	assert.True(t, canExecute, "the engine role may execute pg_control_system()")

	engineURL := withUser(t, dbURL, engine, leastPrivilegeEnginePassword)
	enginePool, err := dbconn.NewPool(t.Context(), dbconn.Config{
		URL:           engineURL,
		MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{}),
	})
	require.NoError(t, err)
	t.Cleanup(enginePool.Close)

	v, err := migrate.Run(t.Context(), enginePool,
		parseOne(t, "ALTER TABLE app.orders ALTER COLUMN id TYPE bigint"),
		copySwapRunOptions(engineURL, "app.orders"))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	var typ, tableOwner string
	require.NoError(t, admin.QueryRow(t.Context(), `
		SELECT pg_catalog.format_type(a.atttypid, a.atttypmod), c.relowner::pg_catalog.regrole::pg_catalog.text
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		WHERE a.attrelid = 'app.orders'::pg_catalog.regclass
		  AND a.attname = 'id'`).Scan(&typ, &tableOwner))
	assert.Equal(t, "bigint", typ)
	assert.Equal(t, owner, tableOwner, "the swapped-in table belongs to the owner, not the engine role")
}

// assertStopsBeforeAnyStatement runs the retype through Run and, as a
// desired schema that also adds a column natively ahead of the retype,
// through RunDesired, both on runPool with opts, and asserts that each stops
// with an error other than the mismatch and that nothing was executed: no
// verdict, no statement attempted, the source and the native column
// untouched, and no engine schema in the pool's database. It returns the
// two errors, Run's first.
func assertStopsBeforeAnyStatement(t *testing.T, d twoDatabases, runPool *pgxpool.Pool, schema string, opts migrate.Options) []error {
	t.Helper()
	var mismatch *migrate.CopySwapConnectionMismatchError

	v, runErr := migrate.Run(t.Context(), runPool,
		parseOne(t, fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN id TYPE bigint", schema)), opts)
	require.Error(t, runErr)
	assert.NotErrorAs(t, runErr, &mismatch)
	assert.Zero(t, v, "nothing was executed, so there is no verdict")

	// Desired-state execution rejects the block-writes acknowledgement, so
	// the desired run takes the same wiring without it.
	desiredOpts := opts
	desiredOpts.CopySwap.BlockWrites = ""
	res, desiredErr := migrate.RunDesired(t.Context(), runPool, migrate.DesiredRequest{
		Schema: schema,
		Desired: parseDesired(t, `CREATE TABLE orders (
			id   bigint PRIMARY KEY,
			qty  integer NOT NULL,
			note text
		)`),
	}, desiredOpts)
	require.Error(t, desiredErr)
	assert.NotErrorAs(t, desiredErr, &mismatch)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	assert.Empty(t, res.Verdicts, "no statement was attempted")

	assert.Equal(t, "integer", d.columnType(t, schema), "the source is untouched")
	var hasNote bool
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'note')`, schema).Scan(&hasNote))
	assert.False(t, hasNote, "the native statement ahead of the retype did not run")
	assert.False(t, hasEngineSchema(t, d.poolURL), "no checkpoint row was written")
	return []error{runErr, desiredErr}
}

// databaseName returns the database a URL-form DSN names.
func databaseName(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	name := strings.TrimPrefix(u.Path, "/")
	require.NotEmpty(t, name, "the DSN names no database")
	return name
}

// withDatabase returns a URL-form DSN with its database replaced by name.
func withDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// withUser returns a URL-form DSN that logs in as user with password.
func withUser(t *testing.T, dsn, user, password string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword(user, password)
	return u.String()
}

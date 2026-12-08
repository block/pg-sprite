package migrate_test

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests pin the checks migrate.Run makes of a CREATE TABLE ...
// PARTITION OF before the online create runs, one refusal each, and the
// order between neighbouring checks: the statement's shape, then its
// acknowledgements, then the parent, then the role's access to the parent,
// then its right to create in the new table's schema, and last the
// connection the online attach opens. Every refusal leaves the new table
// uncreated.

// A partition name with no schema is refused: PostgreSQL would create it in
// the session's first search_path schema, which need not be the one
// pg-sprite creates it in.
func TestRunRefusesAnUnqualifiedPartitionName(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			CREATE TABLE orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
		assert.False(t, tableExists(t, pool, "public", "orders_2028"))
	})
}

// A PARTITION OF with a clause the online create does not carry to the
// table it builds, here IF NOT EXISTS, is refused as a capability boundary.
// The shape is read before the acknowledgements, so an acknowledgement
// beside it, which is otherwise a usage error, does not change the verdict.
func TestRunRefusesAPartitionOfWithAClauseTheOnlineCreateDoesNotTake(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		opts.Force = schema + ".orders_2028"

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			CREATE TABLE IF NOT EXISTS %[1]s.orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
	})
}

// A parent that does not exist ends the run in the parent check's error,
// with nothing created.
func TestRunReturnsTheParentCheckForAPartitionOfAMissingTable(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)

		_, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders_2028
			    PARTITION OF %[1]s.invoices
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
		require.ErrorIs(t, err, preflight.ErrTableNotFound)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
	})
}

// orders_2027 is a plain table, so no partition of it can be created: the
// verdict is unsupported-statement, environmental, on that table. The parent
// is read before the role's access, so a role that could not run the create
// at all still gets this verdict, and before the connection, so a run with
// no connection does too.
func TestRunRefusesAPartitionOfATableThatIsNotPartitionedBeforeTheRoleAndConnection(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		sql := fmt.Sprintf(`
			CREATE TABLE %[1]s.orders_2028
			    PARTITION OF %[1]s.orders_2027
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)
		stranger, _ := partitionRole(t, pool, opts, schema)
		noConnection := opts
		noConnection.Connection = dbconn.Config{}

		for name, run := range map[string]struct {
			pool *pgxpool.Pool
			opts migrate.Options
		}{
			"as the owner":                      {pool, opts},
			"as a role that does not own it":    {stranger, opts},
			"with no connection for the attach": {pool, noConnection},
		} {
			t.Run(name, func(t *testing.T) {
				v, err := migrate.Run(t.Context(), run.pool, parseOne(t, sql), run.opts)
				require.NoError(t, err)
				assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
				assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
				assert.Equal(t, verdict.ClassEnvironmental, v.Class)
				assert.Equal(t, schema+".orders_2027", v.Table)
				assert.False(t, tableExists(t, pool, schema, "orders_2028"))
			})
		}
	})
}

// The online attach builds the parent's indexes on the new table, so the
// role needs the index-build tier on the parent: membership in its owner.
// A role with USAGE and CREATE on the schema but no membership is refused
// insufficient-privileges, before the connection is checked. Once the role
// owns the parent, the same run passes every privilege check and stops at
// the missing connection, so ownership is what the refusal turned on.
func TestRunRefusesAPartitionCreateByARoleThatDoesNotOwnTheParent(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		stranger, role := partitionRole(t, pool, opts, schema)
		grantOnSchema(t, pool, "CREATE", schema, role)
		opts.Connection = dbconn.Config{}

		sql := fmt.Sprintf(createOrders2028, schema)

		v, err := migrate.Run(t.Context(), stranger, parseOne(t, sql), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Equal(t, schema+".orders", v.Table)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))

		ownParent(t, pool, schema, role)
		_, err = migrate.Run(t.Context(), stranger, parseOne(t, sql), opts)
		require.ErrorIs(t, err, migrate.ErrConnectionRequired)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
	})
}

// A role that owns the parent and may create in its schema has the
// index-build tier, but the new table goes in another schema, where the role
// has USAGE and no CREATE: the create is refused insufficient-privileges,
// before the connection is checked. Once the role may create there, the
// same run passes every privilege check and stops at the missing
// connection, so the CREATE on the new table's schema is what the refusal
// turned on.
func TestRunRefusesAPartitionCreateInASchemaTheRoleCannotCreateIn(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		other := testutil.NewSchema(t, pool)
		engine, role := partitionRole(t, pool, opts, schema)
		grantOnSchema(t, pool, "CREATE", schema, role)
		ownParent(t, pool, schema, role)
		grantOnSchema(t, pool, "USAGE", other, role)
		opts.Connection = dbconn.Config{}

		sql := fmt.Sprintf(`
			CREATE TABLE %[2]s.orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema, other)

		v, err := migrate.Run(t.Context(), engine, parseOne(t, sql), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Equal(t, schema+".orders", v.Table)
		assert.False(t, tableExists(t, pool, other, "orders_2028"))

		grantOnSchema(t, pool, "CREATE", other, role)
		_, err = migrate.Run(t.Context(), engine, parseOne(t, sql), opts)
		require.ErrorIs(t, err, migrate.ErrConnectionRequired)
		assert.False(t, tableExists(t, pool, other, "orders_2028"))
	})
}

// A role that neither owns the parent nor may create in the new table's
// schema is refused on the parent's ownership first, so the operator is told
// the membership to grant before the schema grant.
func TestRunRefusesAPartitionCreateOnTheParentsOwnershipBeforeTheNewSchema(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		other := testutil.NewSchema(t, pool)
		stranger, role := partitionRole(t, pool, opts, schema)
		grantOnSchema(t, pool, "CREATE", schema, role)
		grantOnSchema(t, pool, "USAGE", other, role)
		opts.Connection = dbconn.Config{}

		v, err := migrate.Run(t.Context(), stranger, parseOne(t, fmt.Sprintf(`
			CREATE TABLE %[2]s.orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema, other)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Contains(t, v.Detail, fmt.Sprintf("pg_has_role(%s, ", role), "the parent's ownership is the check that refused")
		assert.NotContains(t, v.Detail, fmt.Sprintf("has_schema_privilege(%s, %s, 'CREATE')", role, other))
		assert.False(t, tableExists(t, pool, other, "orders_2028"))
	})
}

// A role that owns the parent but has no USAGE on the new table's schema is
// refused on that USAGE, the first rung of the create check, and nothing is
// created.
func TestRunRefusesAPartitionCreateInASchemaTheRoleCannotUse(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		other := testutil.NewSchema(t, pool)
		engine, role := partitionRole(t, pool, opts, schema)
		grantOnSchema(t, pool, "CREATE", schema, role)
		ownParent(t, pool, schema, role)
		opts.Connection = dbconn.Config{}

		v, err := migrate.Run(t.Context(), engine, parseOne(t, fmt.Sprintf(`
			CREATE TABLE %[2]s.orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema, other)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Contains(t, v.Detail, fmt.Sprintf("has_schema_privilege(%s, %s, 'USAGE')", role, other))
		assert.False(t, tableExists(t, pool, other, "orders_2028"))
	})
}

// A partition named in a schema that does not exist ends the run in the
// create check's error, not a verdict, once the parent's checks have passed,
// and nothing is created.
func TestRunReturnsTheSchemaCheckForAPartitionInAMissingSchema(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			CREATE TABLE no_such_schema.orders_2028
			    PARTITION OF %[1]s.orders
			    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
		require.ErrorIs(t, err, preflight.ErrSchemaNotFound)
		assert.Empty(t, v.Outcome)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
	})
}

// The online attach opens a session of its own from Options.Connection, so
// a run with none is an error once every other check has passed, and
// creates nothing.
func TestRunRequiresAConnectionForThePartitionCreate(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		opts.Connection = dbconn.Config{}

		_, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(createOrders2028, schema)), opts)
		require.ErrorIs(t, err, migrate.ErrConnectionRequired)
		assert.False(t, tableExists(t, pool, schema, "orders_2028"))
	})
}

// partitionRole creates a login role with USAGE on schema and returns a pool
// connected as it, on the server opts.Connection reaches.
func partitionRole(t *testing.T, pool *pgxpool.Pool, opts migrate.Options, schema string) (*pgxpool.Pool, string) {
	t.Helper()
	const password = "partition-create-password"
	role := testutil.NewRole(t, pool, "LOGIN PASSWORD '"+password+"'")
	grantOnSchema(t, pool, "USAGE", schema, role)
	u, err := url.Parse(opts.Connection.URL)
	require.NoError(t, err)
	u.User = url.UserPassword(role, password)
	engine, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
	require.NoError(t, err)
	t.Cleanup(engine.Close)
	return engine, role
}

// grantOnSchema grants privileges on schema to role, and revokes them when
// the test ends, so the role can be dropped.
func grantOnSchema(t *testing.T, pool *pgxpool.Pool, privileges, schema, role string) {
	t.Helper()
	grantee := pgx.Identifier{role}.Sanitize()
	_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT %s ON SCHEMA %s TO %s", privileges, schema, grantee))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("REVOKE %s ON SCHEMA %s FROM %s", privileges, schema, grantee))
		if err != nil {
			t.Logf("revoke %s on schema %s from %s: %v", privileges, schema, role, err)
		}
	})
}

// ownParent gives role the orders table and its one partition, orders_2026,
// and drops orders (and with it the partition) when the test ends, so the
// role can be dropped. A fixture that adds a partition must add it here.
// The session is granted membership in role first: from PostgreSQL 16 a
// session that is not superuser, such as Supabase's admin role, must be able
// to SET ROLE to a table's new owner, and a role it created without being
// superuser it holds only with ADMIN. The grantee is named, not written
// CURRENT_USER: Supabase's utility hook crashes the backend on a GRANT to
// CURRENT_USER. Such a session can also give a table only to a role with
// CREATE on its schema, so the caller grants that first.
func ownParent(t *testing.T, pool *pgxpool.Pool, schema, role string) {
	t.Helper()
	var session string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_user").Scan(&session))
	_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT %s TO %s", pgx.Identifier{role}.Sanitize(), pgx.Identifier{session}.Sanitize()))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %[1]s.orders OWNER TO %[2]s;
		ALTER TABLE %[1]s.orders_2026 OWNER TO %[2]s`, schema, pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("DROP TABLE %s.orders", schema))
		if err != nil {
			t.Logf("drop %s.orders: %v", schema, err)
		}
	})
}

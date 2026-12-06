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
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests run the online attach as a role that owns the partitioned
// orders table ordersToAttach makes and holds USAGE and CREATE on its
// schema, but lacks the access the attach needs on the table it attaches.
// The run refuses before it gives that table anything, where it would
// otherwise stop at its first step on the server's permission error.

// asParentOwner makes a login role the owner of orders and orders_2026 in
// schema, with USAGE and CREATE on the schema, and returns a pool and
// options that connect as it, and the role.
func asParentOwner(t *testing.T, admin *pgxpool.Pool, opts migrate.Options, schema string) (*pgxpool.Pool, migrate.Options, string) {
	t.Helper()
	const password = "parent-owner-password"
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	_, err := admin.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %[1]s.orders OWNER TO %[2]s;
		ALTER TABLE %[1]s.orders_2026 OWNER TO %[2]s;
		GRANT USAGE, CREATE ON SCHEMA %[1]s TO %[2]s`,
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	t.Cleanup(func() { dropOwnedBy(t, admin, role) })
	u, err := url.Parse(opts.Connection.URL)
	require.NoError(t, err)
	u.User = url.UserPassword(role, password)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	opts.Connection = dbconn.Config{URL: u.String()}
	return pool, opts, role
}

// dropOwnedBy drops what role owns and its grants, so the role itself can be
// dropped once the test ends.
func dropOwnedBy(t *testing.T, admin *pgxpool.Pool, role string) {
	t.Helper()
	// t.Context is cancelled by cleanup time; strip the cancellation.
	if _, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+pgx.Identifier{role}.Sanitize()+" CASCADE"); err != nil {
		t.Logf("drop what %s owns: %v", role, err)
	}
}

// orders_2027 belongs to another ordinary role. PostgreSQL lets only a
// member of the table's owner add the attach's proof CHECK, build the
// parent's indexes on it, and attach it, so the run refuses as
// insufficient-privileges, naming the transfer of orders_2027 the refusal
// offers beside the membership grant, and adds nothing to the table.
func TestRunOnlineAttachRefusesATableTheRoleDoesNotOwn(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		admin, opts, schema := newSchema(t)
		pool, opts, _ := asParentOwner(t, admin, opts, schema)
		other := testutil.NewRole(t, admin, "")
		_, err := admin.Exec(t.Context(), fmt.Sprintf(`
			ALTER TABLE %[1]s.orders_2027 OWNER TO %[2]s`,
			pgx.Identifier{schema}.Sanitize(), pgx.Identifier{other}.Sanitize()))
		require.NoError(t, err)
		t.Cleanup(func() { dropOwnedBy(t, admin, other) })

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %[1]s.orders
			    ATTACH PARTITION %[1]s.orders_2027
			    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, schema+".orders", v.Table)
		assert.Contains(t, v.Detail,
			fmt.Sprintf("ALTER TABLE %s OWNER TO <role>", pgx.Identifier{schema, "orders_2027"}.Sanitize()))
		assert.Empty(t, partitionBoundOf(t, admin, schema, "orders_2027"))
		assert.Zero(t, constraintsOn(t, admin, schema, "orders_2027"))
	})
}

// The role owns orders_2027 too, but it lives in a second schema where the
// role holds USAGE and not CREATE, which PostgreSQL requires to build the
// parent's indexes on it. The run refuses as insufficient-privileges,
// naming the grant on that schema, and adds nothing to the table.
func TestRunOnlineAttachRefusesATableInASchemaTheRoleCannotCreateIn(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		admin, opts, schema := newSchema(t)
		pool, opts, role := asParentOwner(t, admin, opts, schema)
		archive := testutil.NewSchema(t, admin)
		_, err := admin.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.orders_2027 (
			    id    bigint,
			    day   date,
			    total int
			);
			ALTER TABLE %[1]s.orders_2027 OWNER TO %[2]s;
			GRANT USAGE ON SCHEMA %[1]s TO %[2]s`,
			pgx.Identifier{archive}.Sanitize(), pgx.Identifier{role}.Sanitize()))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %[1]s.orders
			    ATTACH PARTITION %[2]s.orders_2027
			    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema, archive)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Contains(t, v.Detail, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
			pgx.Identifier{archive}.Sanitize(), pgx.Identifier{role}.Sanitize()))
		assert.Empty(t, partitionBoundOf(t, admin, archive, "orders_2027"))
		assert.Zero(t, constraintsOn(t, admin, archive, "orders_2027"))
	})
}

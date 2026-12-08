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
//
// The admin connection is not a superuser on every fixture (Supabase's
// postgres role is not), so every handover of a table to a role first makes
// the admin a member of that role and gives the role CREATE on the table's
// schema, which ALTER TABLE ... OWNER TO needs; a grant the scenario must
// not keep is revoked right after. The admin is named, not CURRENT_USER:
// the Supabase image crashes on GRANT ... TO CURRENT_USER.

// handOver makes role the owner of the tables in schema, as a non-superuser
// admin can, and leaves role CREATE on schema only when keepCreate is set.
func handOver(t *testing.T, admin *pgxpool.Pool, schema, role string, keepCreate bool, tables ...string) {
	t.Helper()
	s, r := pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()
	exec(t, admin, fmt.Sprintf(`GRANT %s TO %s`, r, pgx.Identifier{adminName(t, admin)}.Sanitize()))
	exec(t, admin, fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA %s TO %s`, s, r))
	for _, table := range tables {
		exec(t, admin, fmt.Sprintf(`ALTER TABLE %s OWNER TO %s`, pgx.Identifier{schema, table}.Sanitize(), r))
	}
	if !keepCreate {
		exec(t, admin, fmt.Sprintf(`REVOKE CREATE ON SCHEMA %s FROM %s`, s, r))
	}
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), sql)
	require.NoError(t, err)
}

// asParentOwner makes a login role the owner of orders and orders_2026 in
// schema, with USAGE and CREATE on the schema, and returns a pool and
// options that connect as it, and the role.
func asParentOwner(t *testing.T, admin *pgxpool.Pool, opts migrate.Options, schema string) (*pgxpool.Pool, migrate.Options, string) {
	t.Helper()
	const password = "parent-owner-password"
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	t.Cleanup(func() { dropOwnedBy(t, admin, role) })
	handOver(t, admin, schema, role, true, "orders", "orders_2026")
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

// assertAttachRefusedOnPrivileges checks the refusal of an attach whose
// table the role may not change: insufficient-privileges, environmental,
// naming the fix, and nothing given to the table.
func assertAttachRefusedOnPrivileges(t *testing.T, v verdict.Verdict, admin *pgxpool.Pool, schema, fix string) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Contains(t, v.Detail, "on the table to attach, ", "the detail names which table the grant is for")
	assert.Contains(t, v.Detail, fix)
	assert.Empty(t, partitionBoundOf(t, admin, schema, "orders_2027"))
	assert.Zero(t, constraintsOn(t, admin, schema, "orders_2027"))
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
		t.Cleanup(func() { dropOwnedBy(t, admin, other) })
		handOver(t, admin, schema, other, false, "orders_2027")

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %[1]s.orders
			    ATTACH PARTITION %[1]s.orders_2027
			    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, schema+".orders", v.Table)
		assertAttachRefusedOnPrivileges(t, v, admin, schema,
			fmt.Sprintf("ALTER TABLE %s OWNER TO <role>", pgx.Identifier{schema, "orders_2027"}.Sanitize()))
	})
}

// The same table spelled unqualified, as attachOrders2027 spells it, is the
// one in the parent's schema: the attach resolves the name on the parent's
// schema and then public, and so does the check. A public.orders_2027 the
// role owns does not stand in for it.
func TestRunOnlineAttachChecksTheUnqualifiedTableTheAttachResolves(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		admin, opts, schema := newSchema(t)
		pool, opts, role := asParentOwner(t, admin, opts, schema)
		other := testutil.NewRole(t, admin, "")
		t.Cleanup(func() { dropOwnedBy(t, admin, other) })
		handOver(t, admin, schema, other, false, "orders_2027")
		exec(t, admin, `
			CREATE TABLE public.orders_2027 (
			    id    bigint,
			    day   date,
			    total int
			)`)
		t.Cleanup(func() {
			if _, err := admin.Exec(context.WithoutCancel(t.Context()), `DROP TABLE IF EXISTS public.orders_2027`); err != nil {
				t.Logf("drop public.orders_2027: %v", err)
			}
		})
		exec(t, admin, fmt.Sprintf(`GRANT %s TO %s`, pgx.Identifier{role}.Sanitize(), pgx.Identifier{adminName(t, admin)}.Sanitize()))
		exec(t, admin, fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO %s`, pgx.Identifier{role}.Sanitize()))
		exec(t, admin, fmt.Sprintf(`ALTER TABLE public.orders_2027 OWNER TO %s`, pgx.Identifier{role}.Sanitize()))

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
		require.NoError(t, err)
		assertAttachRefusedOnPrivileges(t, v, admin, schema,
			fmt.Sprintf("ALTER TABLE %s OWNER TO <role>", pgx.Identifier{schema, "orders_2027"}.Sanitize()))
		assert.Empty(t, partitionBoundOf(t, admin, "public", "orders_2027"))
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
		exec(t, admin, fmt.Sprintf(`
			CREATE TABLE %s.orders_2027 (
			    id    bigint,
			    day   date,
			    total int
			)`, pgx.Identifier{archive}.Sanitize()))
		handOver(t, admin, archive, role, false, "orders_2027")

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %[1]s.orders
			    ATTACH PARTITION %[2]s.orders_2027
			    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema, archive)), opts)
		require.NoError(t, err)
		assertAttachRefusedOnPrivileges(t, v, admin, archive, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
			pgx.Identifier{archive}.Sanitize(), pgx.Identifier{role}.Sanitize()))
	})
}

// orders_2027 belongs to a group role the connected role is a member of,
// which PostgreSQL counts as owning it, so the check admits the run and the
// attach finishes.
func TestRunOnlineAttachAdmitsATableOwnedByARoleTheRoleIsAMemberOf(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		admin, opts, schema := newSchema(t)
		pool, opts, role := asParentOwner(t, admin, opts, schema)
		owners := testutil.NewRole(t, admin, "")
		t.Cleanup(func() { dropOwnedBy(t, admin, owners) })
		handOver(t, admin, schema, owners, false, "orders_2027")
		exec(t, admin, fmt.Sprintf(`GRANT %s TO %s`, pgx.Identifier{owners}.Sanitize(), pgx.Identifier{role}.Sanitize()))

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", partitionBoundOf(t, admin, schema, "orders_2027"))
	})
}

// A view under the name is not a table the check can read access on; it is
// left to the attach, which refuses it as the table it cannot take, not as
// a privilege the role lacks.
func TestRunOnlineAttachLeavesAViewToTheAttachsOwnRefusal(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		admin, opts, schema := newSchema(t)
		exec(t, admin, fmt.Sprintf(`
			CREATE VIEW %[1]s.orders_2027_view AS
			    SELECT id, day, total FROM %[1]s.orders_2027`, schema))

		v, err := migrate.Run(t.Context(), admin, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %[1]s.orders
			    ATTACH PARTITION %[1]s.orders_2027_view
			    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	})
}

// adminName is the role the admin pool connects as.
func adminName(t *testing.T, admin *pgxpool.Pool) string {
	t.Helper()
	var name string
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT current_user`).Scan(&name))
	return name
}

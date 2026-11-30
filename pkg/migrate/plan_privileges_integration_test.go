package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An application role owns its schema and table but holds only CONNECT on
// the database, as a least-privilege role usually does. Planning a change to
// its table builds the desired table in a scratch schema, which needs CREATE
// on the database, so the plan is refused as an environmental privilege
// refusal naming the exact GRANT. Running that GRANT lets the same plan run.
func TestRunDesiredRefusesARoleWithoutCreateOnTheDatabase(t *testing.T) {
	databaseURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	role := newPlanRole(t, admin)
	schema := testutil.NewSchema(t, admin)
	quotedRole := pgx.Identifier{role}.Sanitize()
	_, err = admin.Exec(t.Context(), fmt.Sprintf(`
		ALTER SCHEMA %[1]s OWNER TO %[2]s;
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY);
		ALTER TABLE %[1]s.orders OWNER TO %[2]s`, pgx.Identifier{schema}.Sanitize(), quotedRole))
	require.NoError(t, err)
	var database string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&database))

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.SwitchedRoleURL(t, databaseURL, role)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	request := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, "CREATE TABLE orders (id bigint PRIMARY KEY, note text)")}

	grant := fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", pgx.Identifier{database}.Sanitize(), quotedRole)
	res, err := migrate.RunDesired(t.Context(), pool, request, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, res.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, res.Class)
	assert.Contains(t, res.Detail, "missing access for planning a schema file")
	assert.Contains(t, res.Detail, "provision with: "+grant)
	live, err := schemadiff.Introspect(t.Context(), admin, schema, "orders")
	require.NoError(t, err)
	assert.Len(t, live.Columns, 1, "a refused plan changes nothing")

	_, err = admin.Exec(t.Context(), grant)
	require.NoError(t, err)
	res, err = migrate.RunDesired(t.Context(), pool, request, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
}

// The plan check reads the session it is given, so it answers for the role a
// session runs as. Walked grant by grant: USAGE on the schema first, then
// CREATE on the database, each refusal naming the exact statement, and
// running exactly that statement unlocks the next.
func TestCheckPlanPrivilegesWalksTheGrants(t *testing.T) {
	databaseURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	role := newPlanRole(t, admin)
	schema := testutil.NewSchema(t, admin)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.SwitchedRoleURL(t, databaseURL, role)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var database string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&database))
	quotedRole := pgx.Identifier{role}.Sanitize()

	err = preflight.CheckPlanPrivileges(t.Context(), pool, schema)
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "want a *preflight.PrivilegeError, got %v", err)
	assert.Equal(t, preflight.TierConnect, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pgx.Identifier{schema}.Sanitize(), quotedRole), privErr.Grant)
	_, err = admin.Exec(t.Context(), privErr.Grant)
	require.NoError(t, err)

	err = preflight.CheckPlanPrivileges(t.Context(), pool, schema)
	privErr, ok = errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "want a *preflight.PrivilegeError, got %v", err)
	assert.Equal(t, preflight.TierPlan, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", pgx.Identifier{database}.Sanitize(), quotedRole), privErr.Grant)
	_, err = admin.Exec(t.Context(), privErr.Grant)
	require.NoError(t, err)

	require.NoError(t, preflight.CheckPlanPrivileges(t.Context(), pool, schema))
	require.NoError(t, preflight.CheckPlanPrivileges(t.Context(), pool, "no_such_schema"), "a missing schema is left to the plan")
}

// newPlanRole creates a throwaway role the admin can switch a session to and
// hand objects to. The admin is not a superuser on every fixture (Supabase's
// postgres role is not), so it takes membership in the role; the role is no
// member of the admin, so a session switched to it holds only its own grants.
// The grantee is spelled by name: the Supabase image crashes on
// GRANT ... TO CURRENT_USER.
func newPlanRole(t *testing.T, admin *pgxpool.Pool) string {
	t.Helper()
	role := testutil.NewRole(t, admin, "NOLOGIN")
	t.Cleanup(func() {
		// What the role owns or was granted goes before the role's drop;
		// cleanups run in reverse, so this runs first.
		_, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+pgx.Identifier{role}.Sanitize())
		assert.NoError(t, err)
	})
	var adminRole string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	_, err := admin.Exec(t.Context(), "GRANT "+pgx.Identifier{role}.Sanitize()+" TO "+pgx.Identifier{adminRole}.Sanitize())
	require.NoError(t, err)
	return role
}

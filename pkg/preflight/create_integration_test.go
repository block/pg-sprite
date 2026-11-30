package preflight_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The off-ladder create check, walked grant by grant: each missing access
// is a typed refusal naming the exact provisioning statement whose grantee
// is the engine role itself, and applying exactly that statement unlocks
// the next rung.
func TestCheckCreatePrivilegesWalksTheGrants(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := testutil.NewSchema(t, admin)

	const password = "create-test-password"
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	engine := connectAs(t, serverURL, role, password)
	ctx := t.Context()

	// No USAGE on the schema yet.
	_, err = preflight.CheckCreatePrivileges(ctx, engine, schema)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierConnect, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()), privErr.Grant)

	_, err = admin.Exec(ctx, privErr.Grant)
	require.NoError(t, err)

	// USAGE held, CREATE still missing: the off-ladder tier, and the
	// grantee is the connected role — no owner exists to inherit from.
	_, err = preflight.CheckCreatePrivileges(ctx, engine, schema)
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierCreateTable, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()), privErr.Grant)
	assert.Empty(t, privErr.Hint, "the grant speaks for itself: its grantee is the role the check names")

	_, err = admin.Exec(ctx, privErr.Grant)
	require.NoError(t, err)

	proof, err := preflight.CheckCreatePrivileges(ctx, engine, schema)
	require.NoError(t, err)
	assert.Equal(t, role, proof.Role())
	assert.Equal(t, role, proof.Owner(), "owner-less: the connected role creates and owns")
	assert.False(t, proof.SetsRole())
	assert.Equal(t, schema, proof.Schema())
}

func TestCheckCreatePrivilegesRefusesMissingSchema(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, err = preflight.CheckCreatePrivileges(t.Context(), pool, "no_such_schema")
	assert.ErrorIs(t, err, preflight.ErrSchemaNotFound)
}

func TestCheckCreatePrivilegesAsRefusals(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	const password = "create-as-password"
	owner := testutil.NewRole(t, admin, "NOLOGIN")
	engineRole := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	engine := connectAs(t, serverURL, engineRole, password)

	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, "no_such_owner")
	assert.ErrorIs(t, err, preflight.ErrCreateOwnerNotFound)
	var privilegeErr *preflight.PrivilegeError
	assert.NotErrorAs(t, err, &privilegeErr, "no GRANT can provision a role that does not exist")

	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, fmt.Sprintf("pg_has_role(%s, %s, 'MEMBER')", engineRole, owner), privilegeErr.Check,
		"SET ROLE consults membership, so membership is the gate")
	expectedGrant := fmt.Sprintf("GRANT %s TO %s", pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engineRole}.Sanitize())
	var version int
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version))
	if version >= 160000 {
		expectedGrant += " WITH SET TRUE"
	}
	assert.Equal(t, expectedGrant, privilegeErr.Grant)

	_, err = admin.Exec(t.Context(), expectedGrant)
	require.NoError(t, err)
	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()), privilegeErr.Grant)
	_, err = admin.Exec(t.Context(), privilegeErr.Grant)
	require.NoError(t, err)
	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s", pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()), privilegeErr.Grant)
	_, err = admin.Exec(t.Context(), privilegeErr.Grant)
	require.NoError(t, err)

	proof, err := preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	require.NoError(t, err)
	assert.Equal(t, engineRole, proof.Role(), "Role is the connected role whose CONNECT and membership were proved")
	assert.Equal(t, owner, proof.Owner(), "Owner is the role the table will be born under")
	assert.True(t, proof.SetsRole())
}

// A create owner that holds administrative power is never offered as a
// membership: SET ROLE to it would hand the engine role that power. The
// refusal asks for an ordinary role as the create owner instead.
func TestCheckCreatePrivilegesAsNeverAdvisesMembershipInAPrivilegedOwner(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	const password = "create-as-privileged-password"
	owner := testutil.NewRole(t, admin, "NOLOGIN CREATEROLE")
	engineRole := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	engine := connectAs(t, serverURL, engineRole, password)

	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	var privilegeErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, preflight.TierCreateTable, privilegeErr.Tier)
	assert.Equal(t, fmt.Sprintf("pg_has_role(%s, %s, 'MEMBER')", engineRole, owner), privilegeErr.Check)
	assert.NotContains(t, privilegeErr.Grant, pgx.Identifier{owner}.Sanitize())
	assert.Contains(t, err.Error(), fmt.Sprintf("the create owner %s is a superuser or holds administrative power", owner))
}

// An engine role that is a member of a privileged create owner, but
// without SET, is not told to take SET: that grant would hand it the
// owner's power. The refusal is the create path's own, naming an ordinary
// role as the create owner, and never the copy-and-swap advice to
// transfer a table, which a create has no table to name in.
func TestCheckCreatePrivilegesAsNeverAdvisesSetIntoAPrivilegedOwner(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	if v := serverVersionNum(t, admin); v < 160000 {
		t.Skipf("membership SET option needs PostgreSQL 16+, server is %d", v)
	}
	const password = "create-as-privileged-noset-password"
	owner := testutil.NewRole(t, admin, "NOLOGIN CREATEROLE")
	engineRole := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT %s TO %s WITH INHERIT TRUE, SET FALSE",
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engineRole}.Sanitize()))
	require.NoError(t, err)
	engine := connectAs(t, serverURL, engineRole, password)

	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	var privilegeErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, preflight.TierCreateTable, privilegeErr.Tier)
	assert.Equal(t, fmt.Sprintf("pg_has_role(%s, %s, 'SET')", engineRole, owner), privilegeErr.Check)
	assert.Equal(t, fmt.Sprintf("GRANT <role> TO %s WITH SET TRUE", pgx.Identifier{engineRole}.Sanitize()), privilegeErr.Grant)
	assert.Contains(t, err.Error(), fmt.Sprintf("the create owner %s is a superuser or holds administrative power", owner))
	assert.NotContains(t, err.Error(), "ALTER TABLE")
}

// A NOINHERIT engine role that is a member of the owner can SET ROLE to it
// — SET ROLE consults membership, not inheritance — so the check admits it,
// and the refusal it gets before the grant is cleared by the exact GRANT
// the refusal prints. Inheritance is what pg_has_role's USAGE mode reports,
// and a gate keyed on it would refuse this session for ever: the printed
// GRANT leaves INHERIT alone.
func TestCheckCreatePrivilegesAsAdmitsNonInheritingMember(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	const password = "create-as-noinherit-password"
	owner := testutil.NewRole(t, admin, "NOLOGIN")
	engineRole := testutil.NewRole(t, admin, "LOGIN NOINHERIT PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	engine := connectAs(t, serverURL, engineRole, password)

	_, err = preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	var privilegeErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privilegeErr)
	assert.Equal(t, fmt.Sprintf("pg_has_role(%s, %s, 'MEMBER')", engineRole, owner), privilegeErr.Check)

	// The remedy the refusal printed is the whole remedy: after it runs,
	// the engine still does not inherit the owner's privileges, yet the
	// check passes because the session can now SET ROLE.
	_, err = admin.Exec(t.Context(), privilegeErr.Grant)
	require.NoError(t, err)
	var inherits bool
	require.NoError(t, engine.QueryRow(t.Context(),
		"SELECT pg_has_role(current_user, $1, 'USAGE')", owner).Scan(&inherits))
	require.False(t, inherits, "the fixture must present a member that does not inherit, or the test proves nothing")

	proof, err := preflight.CheckCreatePrivilegesAs(t.Context(), engine, schema, owner)
	require.NoError(t, err, "the printed GRANT must clear the refusal it accompanied")
	assert.Equal(t, engineRole, proof.Role())
	assert.Equal(t, owner, proof.Owner())
	assert.True(t, proof.SetsRole())
}

// An empty schema resolves the session's creation schema — the schema an
// unqualified CREATE TABLE would land in — and the proof carries it.
func TestCheckCreatePrivilegesResolvesUnqualifiedSchema(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	var creationSchema string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_schema()").Scan(&creationSchema))

	proof, err := preflight.CheckCreatePrivileges(t.Context(), pool, "")
	require.NoError(t, err)
	assert.Equal(t, creationSchema, proof.Schema())
}

// A session whose search_path names no schema has no creation target for
// an unqualified check; the check fails rather than guessing a schema.
func TestCheckCreatePrivilegesRefusesEmptySearchPath(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	const password = "create-test-password"
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	_, err = admin.Exec(t.Context(), fmt.Sprintf("ALTER ROLE %s SET search_path = ''",
		pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)

	engine := connectAs(t, serverURL, role, password)
	_, err = preflight.CheckCreatePrivileges(t.Context(), engine, "")
	assert.ErrorIs(t, err, preflight.ErrNoCreationSchema)
	assert.NotErrorIs(t, err, preflight.ErrSchemaNotFound,
		"an unresolvable search_path is not a missing schema — there is no schema name to report missing")
}

// The create proof reports who owns the schema's existing tables, so a
// caller can tell an operator that a created table will be owned by a role
// none of its neighbors use. Only ordinary and partitioned tables count: a
// view or a sequence is not where the application's table grants live.
func TestCheckCreatePrivilegesReportsTheSchemaTableOwners(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := testutil.NewSchema(t, admin)
	ctx := t.Context()

	const password = "create-test-password"
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	engine := connectAs(t, serverURL, role, password)
	_, err = admin.Exec(ctx, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)

	proof, err := preflight.CheckCreatePrivileges(ctx, engine, schema)
	require.NoError(t, err)
	assert.Empty(t, proof.SchemaTableOwners(), "an empty schema has no neighbors")

	appOwner := testutil.NewRole(t, admin, "")
	otherOwner := testutil.NewRole(t, admin, "")
	viewOwner := testutil.NewRole(t, admin, "")
	q := pgx.Identifier{schema}.Sanitize()
	for _, stmt := range []string{
		fmt.Sprintf("CREATE TABLE %s.orders (id bigint)", q),
		fmt.Sprintf("CREATE TABLE %s.items (id bigint)", q),
		fmt.Sprintf("CREATE TABLE %s.events (id bigint) PARTITION BY RANGE (id)", q),
		fmt.Sprintf("CREATE VIEW %s.order_ids AS SELECT id FROM %s.orders", q, q),
		fmt.Sprintf("ALTER TABLE %s.orders OWNER TO %s", q, pgx.Identifier{appOwner}.Sanitize()),
		fmt.Sprintf("ALTER TABLE %s.items OWNER TO %s", q, pgx.Identifier{appOwner}.Sanitize()),
		fmt.Sprintf("ALTER TABLE %s.events OWNER TO %s", q, pgx.Identifier{otherOwner}.Sanitize()),
		fmt.Sprintf("ALTER VIEW %s.order_ids OWNER TO %s", q, pgx.Identifier{viewOwner}.Sanitize()),
	} {
		_, err = admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	proof, err = preflight.CheckCreatePrivileges(ctx, engine, schema)
	require.NoError(t, err)
	want := []string{appOwner, otherOwner}
	slices.Sort(want)
	assert.Equal(t, want, proof.SchemaTableOwners())
	assert.Equal(t, role, proof.Owner(), "the created table's owner is none of them")
}

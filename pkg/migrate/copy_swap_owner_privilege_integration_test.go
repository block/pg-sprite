package migrate

import (
	"context"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ownerPrivilegeRolePassword is the throwaway engine role's password.
const ownerPrivilegeRolePassword = "owner-privilege-password"

// Copy-and-swap builds the shadow table as the source's owner (SET LOCAL
// ROLE), so the owner, not the engine role, must be able to create in the
// table's schema. Here the engine role holds USAGE and CREATE on the
// schema directly and may SET ROLE to the owner, which holds neither, so
// the shadow's
//
//	CREATE TABLE ... (LIKE orders INCLUDING ALL ...)
//
// run as the owner would fail with permission denied. The route refuses
// the change at its preflight instead, as insufficient-privileges naming
// the owner and the grant, before it builds a shadow or writes a
// checkpoint row. After exactly the refusal's grant, the same statement
// runs to done.
func TestCopyAndSwapRefusesAnOwnerThatCannotCreateInTheSchema(t *testing.T) {
	dbURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	super, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(super.Close)
	schema := testutil.NewSchema(t, super)
	db := copySwapFixture{pool: super, schema: schema}
	db.createOrders(t)

	owner := testutil.NewRole(t, super, "NOLOGIN")
	engine := testutil.NewRole(t, super, "LOGIN PASSWORD '"+ownerPrivilegeRolePassword+"'")
	t.Cleanup(func() {
		// The owner owns orders and the engine role the checkpoint table;
		// hand them back so both roles can be dropped.
		ctx := context.WithoutCancel(t.Context())
		for _, role := range []string{owner, engine} {
			_, err := super.Exec(ctx, `REASSIGN OWNED BY `+pgx.Identifier{role}.Sanitize()+` TO CURRENT_USER`)
			assert.NoError(t, err)
			_, err = super.Exec(ctx, `DROP OWNED BY `+pgx.Identifier{role}.Sanitize())
			assert.NoError(t, err)
		}
	})
	var database, admin string
	require.NoError(t, super.QueryRow(t.Context(), `SELECT current_database(), current_user`).Scan(&database, &admin))
	// The admin connection is not a superuser on every fixture (Supabase's
	// postgres role is not), so OWNER TO needs the admin to be a member of
	// the new owner and the new owner to hold CREATE on the schema, and the
	// cleanup's REASSIGN OWNED needs the admin to be a member of both
	// roles. The owner holds the schema privileges only for the handover,
	// so the run still meets an owner without them. The grantee is spelled
	// by name: the Supabase image crashes on GRANT ... TO CURRENT_USER.
	db.exec(t, fmt.Sprintf(`
		GRANT %[1]s, %[2]s TO %[4]s;
		GRANT USAGE, CREATE ON SCHEMA {schema} TO %[1]s;
		ALTER TABLE {schema}.orders OWNER TO %[1]s;
		REVOKE USAGE, CREATE ON SCHEMA {schema} FROM %[1]s;
		GRANT %[1]s TO %[2]s;
		GRANT USAGE, CREATE ON SCHEMA {schema} TO %[2]s;
		GRANT CREATE ON DATABASE %[3]s TO %[2]s`,
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engine}.Sanitize(), pgx.Identifier{database}.Sanitize(),
		pgx.Identifier{admin}.Sanitize()))

	u, err := url.Parse(dbURL)
	require.NoError(t, err)
	u.User = url.UserPassword(engine, ownerPrivilegeRolePassword)
	cfg := dbconn.Config{URL: u.String(), MaxConnsFloor: CopySwapMinConns(copier.Options{})}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := copySwapFixture{cfg: cfg, pool: pool, schema: schema}

	v, err := f.run(t, `ALTER TABLE {schema}.orders DROP COLUMN note`, f.options())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	grant := fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize())
	assert.Contains(t, v.Detail, "table owner "+owner)
	assert.Contains(t, v.Detail, "provision with: "+grant)
	assert.True(t, db.hasColumn(t, "orders", "note"), "nothing was executed")
	assert.False(t, db.relationExists(t, schemachange.ShadowName(schema, "orders")), "no shadow was built")
	store, err := checkpoint.NewStore(super, checkpoint.Options{})
	require.NoError(t, err)
	_, err = store.Inspect(t.Context(), schema, "orders")
	require.ErrorIs(t, err, checkpoint.ErrTableMissing, "the refusal came before the run wrote anything")

	db.exec(t, grant)
	v, err = f.run(t, `ALTER TABLE {schema}.orders DROP COLUMN note`, f.options())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.False(t, db.hasColumn(t, "orders", "note"), "the gated statement's shape is live")
	assert.EqualValues(t, 2500, db.rowCount(t, "orders"))
}

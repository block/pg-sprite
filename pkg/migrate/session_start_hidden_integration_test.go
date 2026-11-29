package migrate

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here open the table's lock session from a connection that logs
// in as the admin and then switches to an ordinary role through the role
// connection parameter, as a login hook's SET ROLE or a pooler's role
// mapping does. pg_stat_activity shows a session's start only to a current
// role with the privileges of the session's login user or of
// pg_read_all_stats, so without pg_read_all_stats the lock session cannot
// read when it started and the lock is refused before it is taken. Each
// front door must answer that with a failed verdict coded
// table-lock-unconfirmed and leave nothing behind.

// switchedRolePassword is the throwaway login role's password.
const switchedRolePassword = "switched"

// newSwitchableRole creates a throwaway login role with options that the
// fixture's admin may switch to. The admin is not a superuser on every
// fixture (Supabase's postgres role is not), so it takes membership in the
// role; the role is still no member of the admin, so a session switched to
// it cannot read its own start. The grantee is spelled by name: the
// Supabase image crashes on GRANT ... TO CURRENT_USER.
func (f copySwapFixture) newSwitchableRole(t *testing.T, options string) string {
	t.Helper()
	role := testutil.NewRole(t, f.pool, "LOGIN PASSWORD '"+switchedRolePassword+"' "+options)
	t.Cleanup(func() {
		// What the role owns must go before the role's drop; cleanups run
		// in reverse, so this runs first.
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()),
			"DROP OWNED BY "+pgx.Identifier{role}.Sanitize())
		assert.NoError(t, err)
	})
	var adminRole string
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	f.exec(t, `GRANT `+pgx.Identifier{role}.Sanitize()+` TO `+pgx.Identifier{adminRole}.Sanitize())
	return role
}

// grantReadAllStatsOrSkip grants role pg_read_all_stats, which only a
// superuser or a role holding it with ADMIN OPTION may do. Containers and
// the compose database connect as superuser; a fixture whose admin is not
// one, such as Supabase's postgres role, is refused and skips the test.
func grantReadAllStatsOrSkip(t *testing.T, pool *pgxpool.Pool, role string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), "GRANT pg_read_all_stats TO "+pgx.Identifier{role}.Sanitize())
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateInsufficientPrivilege {
		t.Skip("granting pg_read_all_stats needs a superuser or its admin option; the server refused")
	}
	require.NoError(t, err)
}

// giveOrdersTo makes role able to run the copy-and-swap of orders on its
// own: it owns the table, so the shadow is built as its owner; it may
// create in the schema, for the shadow; and it may create in the database,
// for the engine schema that holds the checkpoint store and the write
// fence's function. The run blocks writes, so it decodes no WAL and needs
// no replication access.
func (f copySwapFixture) giveOrdersTo(t *testing.T, role string) {
	t.Helper()
	var database string
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT current_database()").Scan(&database))
	f.exec(t, `GRANT CREATE ON DATABASE `+pgx.Identifier{database}.Sanitize()+` TO `+pgx.Identifier{role}.Sanitize())
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA {schema} TO `+pgx.Identifier{role}.Sanitize())
	f.exec(t, `ALTER TABLE {schema}.orders OWNER TO `+pgx.Identifier{role}.Sanitize())
}

// rolePool is a pool on the fixture's database that logs in as role
// directly, so its sessions read their own start without
// pg_read_all_stats and only the lock session is the switched one.
func (f copySwapFixture) rolePool(t *testing.T, role string) *pgxpool.Pool {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{
		URL:           f.loginURL(t, role, switchedRolePassword),
		MaxConnsFloor: CopySwapMinConns(copier.Options{}),
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// hasWriteFence reports whether orders carries the quiesced run's write
// fence trigger.
func (f copySwapFixture) hasWriteFence(t *testing.T) bool {
	t.Helper()
	var fenced bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_trigger tg
			JOIN pg_catalog.pg_class c ON c.oid = tg.tgrelid
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			  AND c.relname = 'orders'
			  AND tg.tgname = $2
		)`, f.schema, schemachange.WriteFenceTrigger).Scan(&fenced))
	return fenced
}

// assertNoTableLockHolder asserts, from the admin's pool, that no session
// holds orders' table lock.
func (f copySwapFixture) assertNoTableLockHolder(t *testing.T) {
	t.Helper()
	holder, found, err := dbconn.LookupTableLockHolder(t.Context(), f.pool, f.schema, "orders")
	require.NoError(t, err)
	assert.False(t, found, "no session holds the table lock: %+v", holder)
}

// The role owns orders and has everything the quiesced copy-and-swap of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// needs, and its pool logs in as it directly. The lock session is opened
// from Options.CopySwap.Connection, which logs in as the admin and
// switches to the role, which lacks pg_read_all_stats: it cannot read when
// it started, so it cannot tell itself from another holder and Run stops
// before the lock is taken. The verdict is failed with the
// table-lock-unconfirmed code, the error matches
// dbconn.ErrSessionStartHidden, and nothing was created, saved, fenced, or
// held: no shadow, no checkpoint row, no write fence, no table lock, and
// the source keeps its type and takes writes.
func TestCopyAndSwapRefusesALockSessionThatCannotReadItsOwnStart(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.createOrders(t)
	role := f.newSwitchableRole(t, "")
	f.giveOrdersTo(t, role)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	opts := f.options()
	opts.CopySwap.Connection = dbconn.Config{URL: testutil.SwitchedRoleURL(t, f.cfg.URL, role)}

	v, err := Run(t.Context(), f.rolePool(t, role), st, opts)
	require.ErrorIs(t, err, dbconn.ErrSessionStartHidden)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
	assert.Equal(t, f.schema+".orders", v.Table)
	assert.False(t, v.WritesBlocked, "no fence went on")

	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "the source is untouched")
	assert.Equal(t, []string{"orders", "orders_id_seq", "orders_pkey", "orders_qty_idx"}, f.relations(t),
		"no shadow table was built")
	f.assertNoCheckpointRow(t, "orders")
	assert.False(t, f.hasWriteFence(t), "no write fence was put on")
	f.assertNoTableLockHolder(t)
	f.exec(t, `INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'after', 'sku1')`)
}

// The same run with the switched role granted pg_read_all_stats: the lock
// session reads its own start, so the lock is taken and the retype runs
// through copy-and-swap to the end, which shows the refusal above is the
// missing visibility and not a privilege the role lacks for the change.
func TestCopyAndSwapRunsOverALockSessionSwitchedToARoleWithReadAllStats(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.createOrders(t)
	role := f.newSwitchableRole(t, "")
	grantReadAllStatsOrSkip(t, f.pool, role)
	f.giveOrdersTo(t, role)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	opts := f.options()
	opts.CopySwap.Connection = dbconn.Config{URL: testutil.SwitchedRoleURL(t, f.cfg.URL, role)}

	v, err := Run(t.Context(), f.rolePool(t, role), st, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
	assert.Equal(t, int64(2500), f.rowCount(t, "orders"))
	assert.False(t, f.hasWriteFence(t), "the fence came off with the swap")
	f.assertNoTableLockHolder(t)
}

// RunRowSecurity takes orders' table lock from Options.Connection before it
// reads the checkpoint row and enables row security with the readers
// policy. That connection logs in as the admin and switches to a role
// without pg_read_all_stats, so the lock session cannot read when it
// started and the change is refused before the lock is taken: a failed
// verdict with the table-lock-unconfirmed code, an error matching
// dbconn.ErrSessionStartHidden, row security still off with no policy, and
// the table lock free. The pool is the admin's, so the refusal can only be
// the lock session's.
func TestRunRowSecurityRefusesALockSessionThatCannotReadItsOwnStart(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	role := f.newSwitchableRole(t, "")
	opts := f.rowSecurityOptions()
	opts.Connection = dbconn.Config{URL: testutil.SwitchedRoleURL(t, f.cfg.URL, role)}

	v, err := RunRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), opts)
	require.ErrorIs(t, err, dbconn.ErrSessionStartHidden)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
	assert.Equal(t, f.schema+".orders", v.Table)
	assert.Empty(t, v.ExecutedSQL)

	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.False(t, enabled, "nothing was executed")
	assert.Empty(t, policies, "nothing was executed")
	f.assertNoTableLockHolder(t)
}

package migrate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here send a row security change on orders through
// RunRowSecurity, the door that takes the table's lock before it reads the
// checkpoint row and runs the change. The desired file matches the live
// orders table and enables row security with one policy:
//
//	CREATE TABLE orders (
//		id   bigserial PRIMARY KEY,
//		qty  integer NOT NULL,
//		note text,
//		sku  text
//	);
//	CREATE INDEX orders_qty_idx ON orders (qty);
//	ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
//	CREATE POLICY readers ON orders FOR SELECT USING (true);

// lockHeldBound bounds a call that must not wait for a held table lock: a
// call that waited would end in the deadline rather than the held lock's
// error.
const lockHeldBound = 30 * time.Second

// ordersReadersRequest is the request for the desired file above.
func (f copySwapFixture) ordersReadersRequest(t *testing.T) RowSecurityRequest {
	t.Helper()
	desired, err := statement.ParseDesiredWithRowSecurity(`
		CREATE TABLE orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text,
			sku  text
		);
		CREATE INDEX orders_qty_idx ON orders (qty);
		ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
		CREATE POLICY readers ON orders FOR SELECT USING (true);`)
	require.NoError(t, err)
	return RowSecurityRequest{Schema: f.schema, Desired: desired}
}

// rowSecurityOptions is the desired-state policy with the connection the
// table's lock is opened from.
func (f copySwapFixture) rowSecurityOptions() Options {
	opts := DefaultOptions()
	opts.Connection = f.cfg
	return opts
}

// ordersRowSecurity reads whether orders has row security enabled and the
// names of its policies.
func (f copySwapFixture) ordersRowSecurity(t *testing.T, pool *pgxpool.Pool) (bool, []string) {
	t.Helper()
	var enabled bool
	var policies []string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT c.relrowsecurity,
		       COALESCE(ARRAY(
		           SELECT p.polname::text
		           FROM pg_catalog.pg_policy p
		           WHERE p.polrelid = c.oid
		           ORDER BY p.polname), '{}')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
		  AND c.relname = 'orders'`, f.schema).Scan(&enabled, &policies))
	return enabled, policies
}

// requireTableLockFree takes and lets go of orders' table lock, which fails
// while any session still holds it.
func (f copySwapFixture) requireTableLockFree(t *testing.T) {
	t.Helper()
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err, "the table's lock was let go")
	require.NoError(t, lock.Release(t.Context()))
}

// Over the retype of qty stopped in verifying, the row security change
// would add a policy to the source the stopped run recorded, which its
// cutover gate then refuses, so the change is refused with
// copy-and-swap-run-stopped, read under the table's lock, and nothing runs.
func TestRunRowSecurityRefusesOverAStoppedCopySwapRun(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)

	v, err := RunRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), f.rowSecurityOptions())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	f.requireStoppedRunRefusal(t, v)
	assert.Empty(t, v.ExecutedSQL)

	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.False(t, enabled, "nothing was executed")
	assert.Empty(t, policies, "nothing was executed")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the stopped run is left as it was")
	f.requireTableLockFree(t)
}

// Another session holds orders' table lock, as a copy-and-swap run does
// from before it reads the checkpoint row until it ends. No run is stopped
// on the table, so the unlocked forecast admits the change, and a door that
// read the row and then ran the executor would add the policy under the
// run. RunRowSecurity takes the lock first and stops at once, without
// waiting for it: a failed verdict, the held lock's error naming the
// holder, and nothing executed.
func TestRunRowSecurityStopsAtOnceWhileTheTableLockIsHeld(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	holder, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })

	_, stopped, err := AdmitRowSecurityStoppedRun(t.Context(), f.pool, f.schema, "orders")
	require.NoError(t, err)
	require.False(t, stopped, "the row, read without the lock, shows no stopped run")

	ctx, cancel := context.WithTimeout(t.Context(), lockHeldBound)
	defer cancel()
	for name, run := range map[string]func() (verdict.Verdict, error){
		"RunRowSecurity": func() (verdict.Verdict, error) {
			return RunRowSecurity(ctx, f.pool, f.ordersReadersRequest(t), f.rowSecurityOptions())
		},
		"RunReviewedRowSecurity": func() (verdict.Verdict, error) {
			return RunReviewedRowSecurity(ctx, f.pool, f.ordersReadersRequest(t), nil, f.rowSecurityOptions())
		},
	} {
		v, err := run()
		held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
		require.True(t, ok, "%s: want the held lock's error, got %v", name, err)
		assert.Equal(t, holder.BackendPID(), held.Holder.PID, name)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome, "%s: %s", name, v.Detail)
		assert.Equal(t, string(executor.CodeTableLockHeld), v.Code, name)
		assert.Equal(t, f.schema+".orders", v.Table, name)
		assert.Empty(t, v.ExecutedSQL, name)
	}

	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.False(t, enabled, "nothing was executed")
	assert.Empty(t, policies, "nothing was executed")
}

// Over the retype of qty stopped in verifying, with another session holding
// orders' table lock, the held lock is what the change reports: it takes
// the lock before it reads the checkpoint row, so no run can start and stop
// between that read and the change's commit.
func TestRunRowSecurityTakesTheTableLockBeforeItReadsTheCheckpointRow(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	holder, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })

	v, err := RunRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), f.rowSecurityOptions())

	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "the held lock is reported before the row is read, got %v", err)
	assert.Equal(t, holder.BackendPID(), held.Holder.PID)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
}

// A reviewed run binds the change to the reviewed statements, compared under
// the table's lock: a review that leaves out the policy fails as
// row-security-plan-changed with nothing executed, and the review of every statement the change runs
// executes it.
func TestRunReviewedRowSecurityRunsOnlyTheReviewedChange(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	target := pgx.Identifier{f.schema, "orders"}.Sanitize()
	enable := []string{
		"ALTER TABLE " + target + " ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE " + target + " NO FORCE ROW LEVEL SECURITY",
	}
	policy := `CREATE POLICY "readers" ON ` + target + `
    AS PERMISSIVE FOR SELECT TO PUBLIC
    USING (true)`

	v, err := RunReviewedRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), enable, f.rowSecurityOptions())
	require.ErrorIs(t, err, executor.ErrRowSecurityPlanChanged)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	assert.Equal(t, string(executor.CodeRowSecurityPlanChanged), v.Code)
	assert.Empty(t, v.ExecutedSQL)
	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.False(t, enabled, "nothing was executed")
	assert.Empty(t, policies, "nothing was executed")
	f.requireTableLockFree(t)

	reviewed := append(slices.Clone(enable), policy)
	v, err = RunReviewedRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), reviewed, f.rowSecurityOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, reviewed, v.ExecutedSQL)
	enabled, policies = f.ordersRowSecurity(t, f.pool)
	assert.True(t, enabled)
	assert.Equal(t, []string{"readers"}, policies)
	f.requireTableLockFree(t)
}

// With no run on orders, the change enables row security and adds the
// policy in one transaction, on a pool of one connection: the table's lock
// is held on a session of its own outside the pool, so the change's
// transaction has the pool's one connection to itself. The lock is let go
// once the change commits, and a reviewed run of the converged file, whose
// empty review authorizes only a no-op, runs nothing.
func TestRunRowSecurityAddsThePolicyOnAPoolOfOneConnection(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	pool := f.poolOfSize(t, 1)

	v, err := RunRowSecurity(t.Context(), pool, f.ordersReadersRequest(t), f.rowSecurityOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, f.schema+".orders", v.Table)
	// The executor renders the whole row security from the desired
	// catalog: the setting, its FORCE counterpart, and each policy in full.
	target := pgx.Identifier{f.schema, "orders"}.Sanitize()
	assert.Equal(t, []string{
		"ALTER TABLE " + target + " ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE " + target + " NO FORCE ROW LEVEL SECURITY",
		`CREATE POLICY "readers" ON ` + target + `
    AS PERMISSIVE FOR SELECT TO PUBLIC
    USING (true)`,
	}, v.ExecutedSQL)
	enabled, policies := f.ordersRowSecurity(t, pool)
	assert.True(t, enabled)
	assert.Equal(t, []string{"readers"}, policies)
	f.requireTableLockFree(t)

	v, err = RunReviewedRowSecurity(t.Context(), pool, f.ordersReadersRequest(t), []string{}, f.rowSecurityOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Empty(t, v.ExecutedSQL, "the file already matches")
	f.requireTableLockFree(t)
}

// previewOrdersCreate is the reviewed sequence for creating the absent
// orders table of the desired file above with its row security: the table
// and index statements and then the row security, as the create would run
// them.
func (f copySwapFixture) previewOrdersCreate(t *testing.T) []string {
	t.Helper()
	require.False(t, f.relationExists(t, "orders"), "the create is previewed for an absent table")
	plan, err := executor.PreviewDesiredCreateWithRowSecurity(t.Context(), f.pool, f.schema, "",
		f.ordersReadersRequest(t).Desired, f.rowSecurityOptions().Budget.Brief)
	require.NoError(t, err)
	return plan.Statements
}

// With no orders table and no run on its name, the reviewed create runs the
// previewed sequence in one transaction under orders' table lock: the
// table, its index, and its row security commit together, and the lock is
// let go once it commits.
func TestRunReviewedCreateWithRowSecurityCreatesTheTableWithItsPolicy(t *testing.T) {
	f := newCopySwapFixture(t)
	reviewed := f.previewOrdersCreate(t)
	target := pgx.Identifier{f.schema, "orders"}.Sanitize()
	// The file's table and index statements run first, qualified into the
	// fixture's schema as the parser deparses them; the row security is
	// then rendered from the desired catalog, as for an existing table.
	require.Equal(t, []string{
		"CREATE TABLE " + f.schema + ".orders (id bigserial PRIMARY KEY, qty int NOT NULL, note text, sku text)",
		"CREATE INDEX orders_qty_idx ON " + f.schema + ".orders USING btree (qty)",
		"ALTER TABLE " + target + " ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE " + target + " NO FORCE ROW LEVEL SECURITY",
		`CREATE POLICY "readers" ON ` + target + `
    AS PERMISSIVE FOR SELECT TO PUBLIC
    USING (true)`,
	}, reviewed)

	v, err := RunReviewedCreateWithRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), reviewed, f.rowSecurityOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.True(t, v.TableCreated)
	assert.Equal(t, f.schema+".orders", v.Table)
	assert.Equal(t, reviewed, v.ExecutedSQL)
	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.True(t, enabled)
	assert.Equal(t, []string{"readers"}, policies)
	assert.True(t, f.relationExists(t, "orders_qty_idx"))
	f.requireTableLockFree(t)
}

// The retype of qty stopped in verifying, and then orders was dropped
// outside pg-sprite. The shadow's id default reads orders' owned sequence,
// so the drop needs CASCADE, which takes that default and leaves the shadow
// standing. The table is gone, but its checkpoint row still records the
// stopped run, so the name is not free of the run: the reviewed create,
// though it matches the preview, is refused with copy-and-swap-run-stopped,
// read under the table's lock, and nothing is created. The row, the shadow,
// and the stopped run's hold are left for the operator to clear by hand,
// since finishing or discarding the run resolves the table first.
func TestRunReviewedCreateWithRowSecurityRefusesOverAStoppedRunOnADroppedTable(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	f.exec(t, `DROP TABLE {schema}.orders CASCADE`)
	shadow := schemachange.ShadowName(f.schema, "orders")
	require.True(t, f.relationExists(t, shadow), "the stopped run's shadow outlives the drop")
	reviewed := f.previewOrdersCreate(t)

	v, err := RunReviewedCreateWithRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), reviewed, f.rowSecurityOptions())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	f.requireStoppedRunRefusal(t, v)
	assert.False(t, v.TableCreated)
	assert.Empty(t, v.ExecutedSQL)

	assert.False(t, f.relationExists(t, "orders"), "nothing was created")
	assert.True(t, f.relationExists(t, shadow), "the stopped run is left as it was")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the stopped run is left as it was")
	f.requireTableLockFree(t)
}

// Another session holds the table lock on the name orders, as a
// copy-and-swap run, a discard, or another row security change does while
// it works. The lock is keyed on the name, so the reviewed create takes it
// before the table exists and stops at once, without waiting: a failed
// verdict under the held lock's code, the held lock's error naming the
// holder, and nothing created.
func TestRunReviewedCreateWithRowSecurityStopsAtOnceWhileTheTableLockIsHeld(t *testing.T) {
	f := newCopySwapFixture(t)
	reviewed := f.previewOrdersCreate(t)
	holder, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })

	ctx, cancel := context.WithTimeout(t.Context(), lockHeldBound)
	defer cancel()
	v, err := RunReviewedCreateWithRowSecurity(ctx, f.pool, f.ordersReadersRequest(t), reviewed, f.rowSecurityOptions())

	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "want the held lock's error, got %v", err)
	assert.Equal(t, holder.BackendPID(), held.Holder.PID)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	assert.Equal(t, f.schema+".orders", v.Table)
	assert.Empty(t, v.ExecutedSQL)
	assert.False(t, f.relationExists(t, "orders"), "nothing was created")
}

// A review that leaves out the readers policy no longer describes the
// create: the executor compares the whole sequence under the table's lock
// before any target DDL and fails as row-security-plan-changed, so neither
// the table nor its policy is created, and the lock is let go.
func TestRunReviewedCreateWithRowSecurityRefusesADifferentReview(t *testing.T) {
	f := newCopySwapFixture(t)
	previewed := f.previewOrdersCreate(t)
	withoutPolicy := previewed[:len(previewed)-1]

	v, err := RunReviewedCreateWithRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), withoutPolicy, f.rowSecurityOptions())
	require.ErrorIs(t, err, executor.ErrRowSecurityPlanChanged)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	assert.Equal(t, string(executor.CodeRowSecurityPlanChanged), v.Code)
	assert.False(t, v.TableCreated)
	assert.Empty(t, v.ExecutedSQL)
	assert.False(t, f.relationExists(t, "orders"), "nothing was created")
	f.requireTableLockFree(t)
}

// The create was previewed while orders was absent, and then a table took
// the name. The reviewed create no longer describes the change, so it fails
// as row-security-plan-changed, as a stale review does, and its error also
// matches preflight.ErrRelationExists, which is how a host tells the two
// apart and sends the change to the existing table instead. The table that
// took the name is left as it was.
func TestRunReviewedCreateWithRowSecurityRefusesATableThatNowExists(t *testing.T) {
	f := newCopySwapFixture(t)
	reviewed := f.previewOrdersCreate(t)
	f.exec(t, `CREATE TABLE {schema}.orders (
		id bigint PRIMARY KEY
	)`)

	v, err := RunReviewedCreateWithRowSecurity(t.Context(), f.pool, f.ordersReadersRequest(t), reviewed, f.rowSecurityOptions())
	require.ErrorIs(t, err, executor.ErrRowSecurityPlanChanged)
	require.ErrorIs(t, err, preflight.ErrRelationExists)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	assert.Equal(t, string(executor.CodeRowSecurityPlanChanged), v.Code)
	assert.False(t, v.TableCreated)
	assert.Empty(t, v.ExecutedSQL)
	enabled, policies := f.ordersRowSecurity(t, f.pool)
	assert.False(t, enabled, "the table that took the name is left as it was")
	assert.Empty(t, policies)
	f.requireTableLockFree(t)
}

// With Options.CreateOwner set, the reviewed create makes the table as that
// role, the owner the preview was rendered for. The owner is not part of the
// compared sequence, and it decides who the table's policies exempt, so the
// door must carry it to the executor rather than create as the session role.
func TestRunReviewedCreateWithRowSecurityCreatesTheTableAsTheOptionsOwner(t *testing.T) {
	f := newCopySwapFixture(t)
	owner := testutil.NewRole(t, f.pool, "NOLOGIN")
	// The create runs as the owner, so the session takes membership in it.
	// The connection is not a superuser on every fixture (Supabase's
	// postgres role is not), and the grantee is spelled by name: the
	// Supabase image crashes on GRANT ... TO CURRENT_USER.
	var session string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT current_user`).Scan(&session))
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA {schema} TO `+pgx.Identifier{owner}.Sanitize())
	f.exec(t, `GRANT `+pgx.Identifier{owner}.Sanitize()+` TO `+pgx.Identifier{session}.Sanitize())
	opts := f.rowSecurityOptions()
	opts.CreateOwner = owner
	req := f.ordersReadersRequest(t)
	plan, err := executor.PreviewDesiredCreateWithRowSecurity(t.Context(), f.pool, f.schema, owner, req.Desired, opts.Budget.Brief)
	require.NoError(t, err)

	v, err := RunReviewedCreateWithRowSecurity(t.Context(), f.pool, req, plan.Statements, opts)
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)

	var actual string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT tableowner
		FROM pg_catalog.pg_tables
		WHERE schemaname = $1
		  AND tablename = 'orders'`, f.schema).Scan(&actual))
	assert.Equal(t, owner, actual)
	f.requireTableLockFree(t)
}

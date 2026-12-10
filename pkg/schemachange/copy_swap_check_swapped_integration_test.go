package schemachange_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// tightVolume is the free space the tests below report: one byte, far
// below what any copy of the orders table needs, so only a run that
// grows nothing on the volume is admitted.
const tightVolume int64 = 1

// A run that died after its swap committed, before the done save, left a
// cutover row, the shadow under the source's name, and the retained
// source under its _old name, still on the volume. Finishing it drops the
// retained source and saves done, which frees space and builds nothing,
// so the documented composition — schemachange.CheckCopySwap, then
// Runner.Run on the target it mints — admits it on a volume with a byte
// free, and the run reaches done. The fresh-run preflight, which knows
// nothing of the stopped run, is refused at the same figure: it asks for
// twice the table.
//
// The statement is
//
//	ALTER TABLE orders DROP COLUMN note
//
// on the orders table createOrders makes.
func TestCheckCopySwapAdmitsFinishingACommittedSwapOnATightVolume(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	sourceOID := f.relationOID(t, "orders")
	s := f.commitSwapByHand(t, alter)

	env := preflight.CopySwapEnvironment{FreeDiskBytes: tightVolume}
	_, err := preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "orders", env)
	envErr, ok := errors.AsType[*preflight.CopySwapEnvironmentError](err)
	require.True(t, ok, "a fresh run on the tight volume is a disk refusal: %v", err)
	assert.Equal(t, preflight.CopySwapCauseDiskHeadroom, envErr.Cause)

	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "finishing a committed swap is asked for no disk")

	result, err := f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t, "orders").Phase)
	assert.Zero(t, result.Verification, "a resume past the swap copies and verifies nothing")
	assert.True(t, result.FinishedEarlierSwap, "the run only finished the earlier run's swap")
	assert.True(t, result.SwapProven, "the swap was re-derived from the catalog")
	assert.Equal(t, s.built.ShadowOID(), result.Swapped.LiveOID)
	assert.Equal(t, sourceOID, result.Swapped.OldOID)
	assert.True(t, result.OldTableDropped)
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source was dropped, freeing its space")
	assert.False(t, f.hasColumn(t, "orders", "note"))
}

// Finishing a committed swap renames no extended-statistics object: it
// drops the retained source. After the swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed on a table an ordinary role owns, another role adds a
// statistics object to the new table,
//
//	CREATE STATISTICS orders_extra_stat (dependencies) ON qty, sku FROM orders
//	ALTER STATISTICS orders_extra_stat OWNER TO <other role>
//
// which the table's owner cannot rename, so a fresh run is refused for
// the statistics renames' grants, while the resume that only finishes the
// swap is admitted.
func TestCheckCopySwapDoesNotAskFinishingACommittedSwapForStatisticsAccess(t *testing.T) {
	sf, role := newShadowFixtureWithRole(t)
	store, err := checkpoint.NewStore(sf.pool, checkpoint.Options{})
	require.NoError(t, err)
	f := runnerFixture{shadowFixture: sf, store: store}
	f.createOrders(t)
	owner := pgx.Identifier{role}.Sanitize()
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA %s TO `+owner)
	f.exec(t, `ALTER TABLE %s.orders OWNER TO `+owner)
	f.exec(t, `ALTER STATISTICS %s.orders_qty_sku_stat OWNER TO `+owner)
	f.commitSwapByHand(t, `ALTER TABLE %s.orders DROP COLUMN note`)

	other := pgx.Identifier{testutil.NewRole(t, f.pool, "NOLOGIN")}.Sanitize()
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP OWNED BY `+other); err != nil {
			t.Logf("drop what %s owns: %v", other, err)
		}
	})
	f.exec(t, `
		CREATE STATISTICS %s.orders_extra_stat (dependencies)
		ON qty, sku
		FROM %s.orders`)
	f.exec(t, `ALTER STATISTICS %s.orders_extra_stat OWNER TO `+other)

	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}
	_, err = preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "orders", env)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr, "a fresh run renames orders_extra_stat as the table's owner, which does not own it")
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)

	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "finishing the committed swap renames nothing")
}

// Finishing a committed swap creates nothing in the table's schema: it
// drops the retained source as the table's owner, which needs the owner's
// USAGE there and not CREATE. After the swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed on a table an ordinary role owns, the owner's own grants on
// the schema are revoked:
//
//	REVOKE USAGE, CREATE ON SCHEMA <schema> FROM <owner>
//
// The resume that only finishes the swap is refused for USAGE alone. Then
// USAGE is granted to PUBLIC, which the owner holds as every role does:
//
//	GRANT USAGE ON SCHEMA <schema> TO PUBLIC
//
// A fresh run and a restart, which build a shadow in the schema, are still
// refused, granting the owner CREATE; the resume that only finishes the
// swap is admitted and runs to done, dropping the retained source. The
// table carries no statistics object, so every refusal here is the
// owner's schema check, not the statistics renames' grants.
func TestCheckCopySwapAsksFinishingACommittedSwapForTheOwnersUsageAlone(t *testing.T) {
	sf, role := newShadowFixtureWithRole(t)
	store, err := checkpoint.NewStore(sf.pool, checkpoint.Options{})
	require.NoError(t, err)
	f := runnerFixture{shadowFixture: sf, store: store}
	f.createOrders(t)
	f.exec(t, `DROP STATISTICS %s.orders_qty_sku_stat`)
	owner := pgx.Identifier{role}.Sanitize()
	schema := pgx.Identifier{f.schema}.Sanitize()
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA %s TO `+owner)
	f.exec(t, `ALTER TABLE %s.orders OWNER TO `+owner)
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	f.commitSwapByHand(t, alter)
	f.exec(t, `REVOKE USAGE, CREATE ON SCHEMA %s FROM `+owner)
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "finishing the swap drops the retained source as the owner, which needs USAGE: %v", err)
	assert.Equal(t, role, privErr.Owner)
	assert.Equal(t, `GRANT USAGE ON SCHEMA `+schema+` TO `+owner, privErr.Grant, "finishing the swap is not asked for CREATE")

	f.exec(t, `GRANT USAGE ON SCHEMA %s TO PUBLIC`)
	wantCreate := `GRANT CREATE ON SCHEMA ` + schema + ` TO ` + owner
	_, err = preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "orders", env)
	privErr, ok = errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "a fresh run builds a shadow, which needs CREATE: %v", err)
	assert.Equal(t, role, privErr.Owner)
	assert.Equal(t, wantCreate, privErr.Grant, "USAGE held through PUBLIC reaches the owner")
	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapRestart)
	privErr, ok = errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "a restart is checked as a fresh run: %v", err)
	assert.Equal(t, role, privErr.Owner)
	assert.Equal(t, wantCreate, privErr.Grant)

	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "finishing the committed swap creates nothing, so CREATE is not asked")
	assert.True(t, target.FinishesCommittedSwap())
	result, err := f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.True(t, result.FinishedEarlierSwap, "the run only finished the earlier run's swap")
	assert.True(t, result.OldTableDropped)
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the owner dropped the retained source on USAGE alone")
	assert.False(t, f.hasColumn(t, "orders", "note"))
}

// A finish under KeepOld drops nothing as the owner, but the preflight
// runs before the Runner's options are known, so it asks this finish for
// the owner's USAGE too. After the swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed on a table an ordinary role owns, the owner's own grants on
// the schema are revoked:
//
//	REVOKE USAGE, CREATE ON SCHEMA <schema> FROM <owner>
//
// The resume is refused for USAGE alone, naming the owner, and leaves the
// row in cutover, the shadow live, and the retained source under its _old
// name. Once the owner holds USAGE again,
//
//	GRANT USAGE ON SCHEMA <schema> TO <owner>
//
// the resume under KeepOld runs to done and keeps the retained source.
func TestCheckCopySwapAsksAKeepOldFinishOfACommittedSwapForTheOwnersUsage(t *testing.T) {
	f, role := newOwnedOrdersFixture(t)
	owner := pgx.Identifier{role}.Sanitize()
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	sourceOID := f.relationOID(t, "orders")
	s := f.commitSwapByHand(t, alter)
	f.exec(t, `REVOKE USAGE, CREATE ON SCHEMA %s FROM `+owner)
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	_, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	f.requireFinishUsageRefusal(t, err, role)
	// A live finish, which decodes WAL, is asked the same, before any
	// logical decoding fact is read.
	live := env
	live.LogicalDecoding = true
	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", live, schemachange.CopySwapResume)
	f.requireFinishUsageRefusal(t, err, role)
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"), "the shadow is still the live table")
	assert.Equal(t, sourceOID, f.relationOID(t, schemachange.OldName(f.schema, "orders")), "the retained source still bears its _old name")

	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+owner)
	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "the owner's USAGE admits the finish")
	assert.True(t, target.FinishesCommittedSwap())
	result, err := f.runner(t, schemachange.RunOptions{KeepOld: true}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t, "orders").Phase)
	assert.True(t, result.FinishedEarlierSwap, "the run only finished the earlier run's swap")
	assert.False(t, result.OldTableDropped, "KeepOld keeps the retained source")
	assert.Equal(t, sourceOID, f.relationOID(t, schemachange.OldName(f.schema, "orders")), "the retained source is kept under its _old name")
	assert.False(t, f.hasColumn(t, "orders", "note"))
}

// A finish whose retained source an operator already dropped by hand is
// still asked for the owner's USAGE: the preflight sees a committed swap,
// so it asks for USAGE alone, not CREATE, and it asks every finish the
// same, whatever the retained source's state. After the swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed on a table an ordinary role owns, the retained source is
// dropped and the owner's own grants on the schema are revoked:
//
//	DROP TABLE <schema>.<old name>
//	REVOKE USAGE, CREATE ON SCHEMA <schema> FROM <owner>
//
// The resume is refused, leaving the row in cutover and the shadow live.
// Once the owner holds USAGE again the resume runs to done and reports
// the retained source as dropped, with no swap proof, since the catalog
// no longer has the old table to prove it from.
func TestCheckCopySwapAsksAFinishWhoseRetainedSourceWasDroppedByHandForTheOwnersUsage(t *testing.T) {
	f, role := newOwnedOrdersFixture(t)
	owner := pgx.Identifier{role}.Sanitize()
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	s := f.commitSwapByHand(t, alter)
	oldName := schemachange.OldName(f.schema, "orders")
	f.exec(t, `DROP TABLE %s.`+pgx.Identifier{oldName}.Sanitize())
	f.exec(t, `REVOKE USAGE, CREATE ON SCHEMA %s FROM `+owner)
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	_, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	f.requireFinishUsageRefusal(t, err, role)
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"), "the shadow is still the live table")
	assert.False(t, f.relationExists(t, oldName), "the retained source stays gone")

	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+owner)
	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "the owner's USAGE admits the finish")
	assert.True(t, target.FinishesCommittedSwap())
	result, err := f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t, "orders").Phase)
	assert.True(t, result.FinishedEarlierSwap, "the run only finished the earlier run's swap")
	assert.True(t, result.OldTableDropped, "the retained source is gone")
	assert.False(t, result.SwapProven, "no old table is left to prove the swap from")
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"))
}

// From PostgreSQL 16 a role can be a member of another WITH INHERIT FALSE,
// and then it does not hold the other role's privileges:
// has_schema_privilege does not count them, and neither does the server
// when the owner names the retained source through the schema. After the
// swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed on a table an ordinary role owns, the owner's own grants are
// revoked and it holds USAGE only through a role it does not inherit:
//
//	REVOKE USAGE, CREATE ON SCHEMA <schema> FROM <owner>
//	GRANT USAGE ON SCHEMA <schema> TO <group>
//	GRANT <group> TO <owner> WITH INHERIT FALSE
//
// The resume is refused, naming the owner, and leaves the row in cutover,
// the shadow live, and the retained source under its _old name. Once the
// membership inherits,
//
//	GRANT <group> TO <owner> WITH INHERIT TRUE
//
// the resume runs to done, so the refusal was the membership's option.
func TestCheckCopySwapRefusesAFinishWhoseOwnerHoldsUsageOnlyThroughARoleItDoesNotInherit(t *testing.T) {
	f, role := newOwnedOrdersFixture(t)
	major, err := dbconn.ServerMajor(t.Context(), f.pool)
	require.NoError(t, err)
	if major < 16 {
		t.Skip("GRANT ... WITH INHERIT FALSE arrives in PostgreSQL 16")
	}
	owner := pgx.Identifier{role}.Sanitize()
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	sourceOID := f.relationOID(t, "orders")
	s := f.commitSwapByHand(t, alter)
	f.exec(t, `REVOKE USAGE, CREATE ON SCHEMA %s FROM `+owner)
	group := pgx.Identifier{testutil.NewRole(t, f.pool, "NOLOGIN")}.Sanitize()
	t.Cleanup(func() {
		// The group role's grant on the schema would keep the role from
		// being dropped before the schema is.
		if _, err := f.pool.Exec(context.WithoutCancel(t.Context()), `REVOKE USAGE ON SCHEMA `+pgx.Identifier{f.schema}.Sanitize()+` FROM `+group); err != nil {
			t.Logf("revoke the group role's schema grant: %v", err)
		}
	})
	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+group)
	f.exec(t, `GRANT `+group+` TO `+owner+` WITH INHERIT FALSE`)
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	f.requireFinishUsageRefusal(t, err, role)
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"), "the shadow is still the live table")
	assert.Equal(t, sourceOID, f.relationOID(t, schemachange.OldName(f.schema, "orders")), "the retained source still bears its _old name")

	f.exec(t, `GRANT `+group+` TO `+owner+` WITH INHERIT TRUE`)
	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "USAGE held through a role the owner inherits reaches the owner")
	result, err := f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.True(t, result.FinishedEarlierSwap, "the run only finished the earlier run's swap")
	assert.True(t, result.OldTableDropped)
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")))
}

// newOwnedOrdersFixture makes the orders table, without its statistics
// object so no refusal is the statistics renames' grants, owned by an
// ordinary role holding USAGE and CREATE on the schema, and returns the
// fixture and the role.
func newOwnedOrdersFixture(t *testing.T) (runnerFixture, string) {
	t.Helper()
	sf, role := newShadowFixtureWithRole(t)
	store, err := checkpoint.NewStore(sf.pool, checkpoint.Options{})
	require.NoError(t, err)
	f := runnerFixture{shadowFixture: sf, store: store}
	f.createOrders(t)
	f.exec(t, `DROP STATISTICS %s.orders_qty_sku_stat`)
	owner := pgx.Identifier{role}.Sanitize()
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA %s TO `+owner)
	f.exec(t, `ALTER TABLE %s.orders OWNER TO `+owner)
	return f, role
}

// requireFinishUsageRefusal requires err to be the refusal of a finish
// for the owner's USAGE on the schema alone, naming role, and requires
// the refusal to have left the row in cutover.
func (f runnerFixture) requireFinishUsageRefusal(t *testing.T, err error, role string) {
	t.Helper()
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "finishing the swap is asked for the owner's USAGE: %v", err)
	assert.Equal(t, role, privErr.Owner)
	wantGrant := `GRANT USAGE ON SCHEMA ` + pgx.Identifier{f.schema}.Sanitize() + ` TO ` + pgx.Identifier{role}.Sanitize()
	assert.Equal(t, wantGrant, privErr.Grant, "a finish is asked for USAGE alone, not CREATE")
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the refusal wrote nothing")
}

// commitSwapByHand runs alter on orders up to and including the swap, by
// hand, with the row saved the way the Runner saves it before calling
// Cutover: a crash right after the swap's commit leaves exactly this, a
// cutover row and the retained source still on the volume. It returns the
// staged run.
func (f runnerFixture) commitSwapByHand(t *testing.T, alter string) staged {
	t.Helper()
	lock := f.lock(t, "orders")
	s := f.stageUnder(t, lock, "orders", alter)
	proof, err := json.Marshal(s.built)
	require.NoError(t, err)
	require.NoError(t, f.store.Ensure(t.Context()))
	require.NoError(t, f.store.Save(t.Context(), lock, checkpoint.Checkpoint{
		Schema:            f.schema,
		Table:             "orders",
		ShadowTable:       s.built.ShadowTable(),
		Watermark:         copier.NewWatermark(math.MaxInt64),
		SourceFingerprint: s.built.SourceFingerprint(),
		TargetFingerprint: s.built.TargetFingerprint(),
		Phase:             checkpoint.PhaseCutover,
		ShadowProof:       proof,
		Statement:         f.alter(t, alter).SQL(),
	}))
	_, err = f.cutover(t, s, schemachange.CutoverOptions{})
	require.NoError(t, err)
	require.NoError(t, lock.Release(t.Context()))
	require.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source is still on the volume")
	return s
}

// A run stopped right after its cutover save, before the swap ran, also
// left a cutover row, but its swap did not commit: the source is still
// live and the resume verifies and gates again before it swaps, over the
// shadow it built. The preflight measures that row as any resume that
// still copies: it discounts the shadow it finds under the shadow's name
// and asks for the rest of the copy's headroom, so the tight volume that
// admits finishing a committed swap refuses it.
func TestCheckCopySwapStillAsksACutoverRowWhoseSwapDidNotCommitForTheCopy(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	sourceOID := f.relationOID(t, "orders")
	stop := &stopAfter{phase: checkpoint.PhaseCutover}

	_, err := f.run(t, "orders", alter, schemachange.RunOptions{AfterCheckpoint: stop.hook})
	require.ErrorIs(t, err, errStopHere)
	require.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase)
	require.Equal(t, sourceOID, f.relationOID(t, "orders"), "the swap never ran")
	shadow := schemachange.ShadowName(f.schema, "orders")
	require.True(t, f.relationExists(t, shadow), "the shadow still bears its own name")

	env := preflight.CopySwapEnvironment{FreeDiskBytes: tightVolume}
	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	envErr, ok := errors.AsType[*preflight.CopySwapEnvironmentError](err)
	require.True(t, ok, "a resume that still copies is a disk refusal on the tight volume: %v", err)
	assert.Equal(t, preflight.CopySwapCauseDiskHeadroom, envErr.Cause)
	assert.Equal(t, tightVolume, envErr.FreeDiskBytes)
	assert.Positive(t, envErr.HeldShadowBytes, "the shadow built so far is discounted")
	assert.Less(t, envErr.HeldShadowBytes, envErr.RequiredShadowBytes, "only the shadow is discounted, not the whole headroom")
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the refusal wrote nothing")
}

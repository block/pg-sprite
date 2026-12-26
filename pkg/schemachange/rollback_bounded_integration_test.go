package schemachange_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// Each test stops one copy-and-swap transaction that takes ACCESS EXCLUSIVE
// between two of its statements and stalls the network as it does: the
// next statement fails at once on the stop, and the transaction's deferred
// rollback, sent on a live session whose reply never comes, gives way at
// dbconn.RollbackTimeout rather than wait for the network to recover. The
// table lock session runs on its own connection outside the stalling pool,
// so only the transaction under test stalls.

// dropNote is the change the fixtures stage.
const dropNote = `ALTER TABLE %s.orders DROP COLUMN note`

// stopped is run's transaction on f's server, stopped right after its
// statement that starts with stallAfter and bounded by the rollback's cap.
// locked, when set, is the table the transaction holds ACCESS EXCLUSIVE on
// at the stop.
func (f shadowFixture) stopped(stallAfter, locked string, run func(context.Context, *pgxpool.Pool) error) testutil.StoppedTransaction {
	return testutil.StoppedTransaction{
		URL: f.cfg.URL, Direct: f.pool, StallAfter: stallAfter, Locked: locked, Cap: dbconn.RollbackTimeout, Run: run,
	}
}

// builtOrders creates the orders table and builds its shadow under a lock
// session the test holds.
func builtOrders(t *testing.T) (shadowFixture, *dbconn.TableLockSession, preflight.CopySwapTarget, schemachange.BuiltShadow) {
	t.Helper()
	f := newShadowFixture(t)
	f.createOrders(t)
	lock := f.lock(t, "orders")
	target := f.prove(t, "orders")
	built, err := schemachange.BuildShadow(t.Context(), f.pool, lock, target, f.alter(t, dropNote), schemachange.Options{})
	require.NoError(t, err)
	return f, lock, target, built
}

// swappedOrders creates the orders table and swaps its shadow in, keeping
// the source as the old table.
func swappedOrders(t *testing.T) (shadowFixture, *dbconn.TableLockSession, schemachange.SwappedTable) {
	t.Helper()
	f := newShadowFixture(t)
	f.createOrders(t)
	s := f.stage(t, "orders", dropNote)
	swapped, err := f.cutover(t, s, schemachange.CutoverOptions{})
	require.NoError(t, err)
	return f, s.lock, swapped
}

// The cutover's drain marks the WAL in a transaction of its own while the
// swap holds ACCESS EXCLUSIVE on the table, so a marker stopped between its
// BEGIN and its marker must give way at the rollback's cap too, or the swap
// never reaches its own bounded rollback and keeps the lock.
func TestDrainWALMarkerStoppedBeforeItsMarkerRollsBackWithinTheCap(t *testing.T) {
	f := newShadowFixture(t)

	testutil.RequireRollbackGivesWay(t, f.stopped("begin", "", func(ctx context.Context, pool *pgxpool.Pool) error {
		_, err := schemachange.MarkDrainWAL(ctx, pool)
		return err
	}))
}

// The swap stopped once it holds ACCESS EXCLUSIVE on the source and the
// shadow, before it renames either, gives way at the rollback's cap and
// leaves the source live.
func TestSwapStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	f := newShadowFixture(t)
	f.createOrders(t)
	s := f.stage(t, "orders", dropNote)
	ready, err := f.gate(t, s)
	require.NoError(t, err)

	testutil.RequireRollbackGivesWay(t, f.stopped("LOCK TABLE", pgx.Identifier{f.schema, "orders"}.Sanitize(), func(ctx context.Context, pool *pgxpool.Pool) error {
		return schemachange.SwapOnce(ctx, pool, s.lock, ready)
	}))

	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "orders"), "the stopped swap renamed nothing")
}

// The old-table drop stopped once it holds ACCESS EXCLUSIVE on the
// retained source, before it reads its OID, gives way at the rollback's
// cap and drops nothing.
func TestDropOldTableStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	f, lock, swapped := swappedOrders(t)

	testutil.RequireRollbackGivesWay(t, f.stopped("LOCK TABLE", pgx.Identifier{f.schema, swapped.OldTable()}.Sanitize(), func(ctx context.Context, pool *pgxpool.Pool) error {
		return schemachange.DropOldTable(ctx, pool, lock, swapped, schemachange.Options{})
	}))

	assert.True(t, f.relationExists(t, swapped.OldTable()), "the stopped drop removed nothing")
}

// The write fence's drop from the retained source stopped once it holds
// ACCESS EXCLUSIVE on that table, before it reads its OID, gives way at
// the rollback's cap.
func TestDropWriteFenceStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	f, lock, swapped := swappedOrders(t)

	testutil.RequireRollbackGivesWay(t, f.stopped("LOCK TABLE", pgx.Identifier{f.schema, swapped.OldTable()}.Sanitize(), func(ctx context.Context, pool *pgxpool.Pool) error {
		return schemachange.DropWriteFenceFromOld(ctx, pool, lock, swapped)
	}))
}

// The shadow drop takes ACCESS EXCLUSIVE with its DROP TABLE, its last
// statement before the commit, and a stop after it fails the commit, on
// which pgx closes the connection without a rollback. So the drop is
// stopped after the read that resolves the shadow, the statement before
// the DROP TABLE, and gives way at the rollback's cap with the shadow
// kept.
func TestDropShadowStoppedBeforeItsDropRollsBackWithinTheCap(t *testing.T) {
	f, lock, target, built := builtOrders(t)

	testutil.RequireRollbackGivesWay(t, f.stopped("SELECT c.oid, c.relkind", "", func(ctx context.Context, pool *pgxpool.Pool) error {
		return schemachange.DropShadow(ctx, pool, lock, target, schemachange.Options{})
	}))

	assert.True(t, f.relationExists(t, built.ShadowTable()), "the stopped drop removed nothing")
}

// The discard's drop of the shadow a row's proof records ends, like
// DropShadow, with its DROP TABLE, so it is stopped after the read that
// resolves the shadow, and gives way at the rollback's cap with the
// shadow kept.
func TestDropRecordedShadowStoppedBeforeItsDropRollsBackWithinTheCap(t *testing.T) {
	f, lock, _, built := builtOrders(t)

	testutil.RequireRollbackGivesWay(t, f.stopped("SELECT c.oid, c.relkind", "", func(ctx context.Context, pool *pgxpool.Pool) error {
		return schemachange.DropRecordedShadow(ctx, pool, lock, built.Proof())
	}))

	assert.True(t, f.relationExists(t, built.ShadowTable()), "the stopped drop removed nothing")
}

package checkpoint_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
)

// A store over a caller's pool whose search_path lists a type named text
// ahead of pg_catalog, one that keeps only three characters, reads back the
// applied position the run saved. Load casts the position through
// pg_catalog.text, so the lookalike never reaches it (CO-9). Were the cast
// bare, the position would come back as 0/1, which decode.ParseLSN accepts,
// and a resume would open its stream from a position the run never saved.
func TestLoadReadsTheSavedPositionUnderALookalikeTextType(t *testing.T) {
	f := newStoreFixture(t)
	f.ensure(t)
	cp := ordersCheckpoint()
	require.NoError(t, f.store.Save(t.Context(), f.ordersLock(t), cp))

	lookalike := testutil.NewLookalikeTextTypePool(t, f.url, f.pool)
	store, err := checkpoint.NewStore(lookalike, checkpoint.Options{Clock: f.clock})
	require.NoError(t, err)

	got, err := store.Load(t.Context(), "app", "orders", cp.Fingerprints())
	require.NoError(t, err)
	assert.Equal(t, cp.LastAppliedLSN, got.LastAppliedLSN)
}

// A store over a caller's pool whose search_path lists an = and a <> on
// text that answer false for every pair finds the target's row. Load
// spells its comparisons OPERATOR(pg_catalog.=), so the lookalikes never
// reach it (CO-9). Were they bare, Load would report the row missing and a
// resume would start the run over.
func TestLoadFindsTheRowUnderLookalikeTextComparisons(t *testing.T) {
	f := newStoreFixture(t)
	f.ensure(t)
	cp := ordersCheckpoint()
	require.NoError(t, f.store.Save(t.Context(), f.ordersLock(t), cp))

	lookalike := testutil.NewLookalikeTextMismatchPool(t, f.url, f.pool)
	store, err := checkpoint.NewStore(lookalike, checkpoint.Options{Clock: f.clock})
	require.NoError(t, err)

	got, err := store.Load(t.Context(), "app", "orders", cp.Fingerprints())
	require.NoError(t, err, "the row is found")
	assert.Equal(t, cp.Watermark, got.Watermark)
}

// A store over the same lookalike pool saves the target's row and deletes
// it again. Both first confirm the table lock from their own transaction on
// that pool, reading pg_locks for the advisory lock in this database; that
// read spells its comparisons OPERATOR(pg_catalog.=) and its casts through
// pg_catalog, so the lookalike text = never decides it (CO-9). Were its
// locktype = 'advisory' bare, the read would find no holder and both would
// refuse with LK-1, leaving a caller's own pool unable to checkpoint.
func TestSaveAndDeleteConfirmTheLockUnderLookalikeTextComparisons(t *testing.T) {
	f := newStoreFixture(t)
	f.ensure(t)
	lock := f.ordersLock(t)
	cp := ordersCheckpoint()

	lookalike := testutil.NewLookalikeTextMismatchPool(t, f.url, f.pool)
	store, err := checkpoint.NewStore(lookalike, checkpoint.Options{Clock: f.clock})
	require.NoError(t, err)

	require.NoError(t, store.Save(t.Context(), lock, cp), "save confirms the lock and writes")
	saved, err := f.store.Load(t.Context(), "app", "orders", cp.Fingerprints())
	require.NoError(t, err, "the row the lookalike pool saved is there")
	assert.Equal(t, cp.Watermark, saved.Watermark)

	require.NoError(t, store.Delete(t.Context(), lock, "app", "orders", cp.Identity()), "delete confirms the lock and removes the row")
	assert.Equal(t, int64(0), f.rowCount(t), "no row is left")
}

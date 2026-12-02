package checkpoint_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
)

// Two orphans, each dropped on a replication connection that fails to
// close once the server has run the drop. The catalog shows each slot
// gone, so each is a drop like any other: listed in Dropped, its
// publication dropped with it, and the pass goes on to the next. The
// close's error rides on Unclosed for the caller to record, and the pass
// returns no error and names nothing in Failed (ST-3).
func TestReapOrphanSlotsCarriesADropWhoseConnectionFailsToCloseOnToThePublication(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, first := d.slotFor(t, "first")
	_, second := d.slotFor(t, "second")
	fault := &testutil.SlotDropFault{FailClose: true}
	cfg := d.cfg
	cfg.BeforeConnect = fault.BeforeConnect

	reaped, err := d.store.ReapOrphanSlots(t.Context(), cfg)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{first.Name(), second.Name()}, reaped.Dropped)
	assert.Empty(t, reaped.Failed)
	assert.Equal(t, int64(2), fault.ClosesFailed(), "both drops' connections failed to close")
	require.Len(t, reaped.Unclosed, 2)
	for i, unclosed := range reaped.Unclosed {
		assert.Equal(t, reaped.Dropped[i], unclosed.Slot, "Unclosed annotates the slots of Dropped, in order")
		assert.ErrorIs(t, unclosed.Err, decode.ErrSlotDroppedConnectionNotClosed)
		assert.ErrorIs(t, unclosed.Err, testutil.ErrInjectedCloseFailure)
	}
	for _, name := range []string{first.Name(), second.Name()} {
		assert.False(t, slotExists(t, d.pool, name), "the server ran the drop of %s", name)
		assert.Equal(t, 0, publicationCount(t, d.pool, name), "the publication of %s went with its slot", name)
	}
}

// A slot of the orphan's name that the catalog still shows after the drop
// is never reported dropped, whatever became of the drop's connection:
// here another process makes a slot of the name between the server's
// answer to the drop and the close, which then fails. The catalog read
// finds a slot of the name, so the pass stops there with the slot in
// Failed alone, and the publication, which the slot of the name may be
// reading, stays (ST-3).
func TestReapOrphanSlotsStopsAtASlotTheCatalogStillShowsAfterAFailedClose(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, slot := d.slotFor(t, "recreated")
	fault := &testutil.SlotDropFault{
		FailClose: true,
		OnClose: func() {
			_, err := d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, slot.Name())
			assert.NoError(t, err, "a slot of the name is made again after the drop")
		},
	}
	cfg := d.cfg
	cfg.BeforeConnect = fault.BeforeConnect

	reaped, err := d.store.ReapOrphanSlots(t.Context(), cfg)

	require.ErrorIs(t, err, decode.ErrInvariantViolation, "a slot of the name after an accepted drop is never a drop")
	require.ErrorIs(t, err, testutil.ErrInjectedCloseFailure, "the close's error rides beside it")
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedConnectionNotClosed)
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	assert.Equal(t, checkpoint.Reaped{Failed: slot.Name()}, reaped)
	assert.Equal(t, int64(1), fault.ClosesFailed())
	assert.True(t, slotExists(t, d.pool, slot.Name()))
	assert.Equal(t, 1, publicationCount(t, d.pool, slot.Name()), "the publication stays with a slot of its name")
}

// publicationCount is how many publications of the name the database has.
func publicationCount(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_catalog.pg_publication WHERE pubname = $1`, name).Scan(&count))
	return count
}

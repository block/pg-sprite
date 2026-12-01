package decode_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/decode"
)

// A drop the server ran whose replication connection then fails to close
// is still a drop: the catalog on the pool shows no slot of the name, so
// the publication is dropped as after a clean drop, and the close's error
// comes back as ErrSlotDroppedConnectionNotClosed, which says nothing of
// the slot or the publication is left (ST-3).
func TestDropSlotWhoseConnectionFailsToCloseDropsThePublicationToo(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	require.NoError(t, slot.Close(t.Context()))
	fault := &testutil.SlotDropFault{FailClose: true}
	cfg := f.cfg
	cfg.BeforeConnect = fault.BeforeConnect

	err := decode.DropSlot(t.Context(), cfg, f.pool, slot.Name())

	require.ErrorIs(t, err, decode.ErrSlotDroppedConnectionNotClosed)
	require.ErrorIs(t, err, testutil.ErrInjectedCloseFailure, "the close's own error is in the chain")
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	assert.Equal(t, int64(1), fault.ClosesFailed(), "the drop's connection is the one whose close failed")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	assert.False(t, found, "the server ran the drop")
	assert.False(t, f.publicationExists(t, slot.Name()), "the publication went after the slot")
}

// A drop the server refuses is not carried on by a close that fails after
// it: a slot a walsender holds is ErrSlotActive, slot and publication stay,
// and the close's error rides beside the refusal without the sentinel that
// would call the drop complete (ST-3).
func TestDropIdleSlotOfAHeldSlotWhoseConnectionFailsToCloseLeavesBoth(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	require.NoError(t, slot.Close(t.Context()))
	f.holdSlot(t, slot)
	fault := &testutil.SlotDropFault{FailClose: true}
	cfg := f.cfg
	cfg.BeforeConnect = fault.BeforeConnect

	err := decode.DropIdleSlot(t.Context(), cfg, f.pool, slot.Name())

	require.ErrorIs(t, err, decode.ErrSlotActive)
	require.ErrorIs(t, err, testutil.ErrInjectedCloseFailure)
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedConnectionNotClosed)
	assert.Equal(t, int64(1), fault.ClosesFailed())
	_, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	assert.True(t, found, "the holder keeps the slot")
	assert.True(t, f.publicationExists(t, slot.Name()), "a slot drop that was refused leaves the publication")
}

// A drop whose wait the caller's context ends is not a drop, and a close
// that fails after it does not make it one: the holder keeps the slot, the
// publication stays, and the close's error rides beside the context's
// without the sentinel that would call the drop complete (ST-3).
func TestDropSlotEndedByItsContextWhoseConnectionFailsToCloseIsNotADrop(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	require.NoError(t, slot.Close(t.Context()))
	release := f.holdSlot(t, slot)
	defer release()
	fault := &testutil.SlotDropFault{FailClose: true}
	cfg := f.cfg
	cfg.BeforeConnect = fault.BeforeConnect

	dropCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	err := decode.DropSlot(dropCtx, cfg, f.pool, slot.Name())

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, testutil.ErrInjectedCloseFailure, "the close's error rides beside the failure")
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedConnectionNotClosed)
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	assert.Equal(t, int64(1), fault.ClosesFailed())
	_, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	assert.True(t, found, "the holder keeps the slot")
	assert.True(t, f.publicationExists(t, slot.Name()), "a slot drop that failed leaves the publication")
}

// Both recoveries in one drop: the replication connection fails to close
// after the server ran the drop, and the first catalog read that confirms
// it loses its backend. The second read on another pool connection shows
// no slot, so the publication is dropped and the close's error comes back
// as ErrSlotDroppedConnectionNotClosed (ST-3).
func TestDropSlotWhoseConnectionFailsToCloseConfirmsOnAFreshRead(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	require.NoError(t, slot.Close(t.Context()))
	fault := &testutil.SlotDropFault{FailClose: true}
	cfg := f.cfg
	cfg.BeforeConnect = fault.BeforeConnect
	var terminated atomic.Int64
	pool := poolLosingASlotReadAfterTheDrop(t, f, fault, &terminated)

	err := decode.DropSlot(t.Context(), cfg, pool, slot.Name())

	require.ErrorIs(t, err, decode.ErrSlotDroppedConnectionNotClosed)
	require.ErrorIs(t, err, testutil.ErrInjectedCloseFailure, "the close's own error is in the chain")
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	assert.Equal(t, int64(1), fault.ClosesFailed())
	assert.Equal(t, int64(1), terminated.Load(), "the first confirming read lost its backend")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	assert.False(t, found, "the server ran the drop")
	assert.False(t, f.publicationExists(t, slot.Name()), "the publication went after the slot")
}

// The catalog read that confirms a drop runs on the pool after the server
// has run it, so a read that fails is made once more: here the first read
// of pg_replication_slots after the drop loses its backend, the second
// read on another pool connection shows no slot, and the drop completes
// with the publication (ST-3).
func TestDropSlotConfirmsOnAFreshReadWhenTheFirstConfirmingReadFails(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	require.NoError(t, slot.Close(t.Context()))
	fault := &testutil.SlotDropFault{}
	cfg := f.cfg
	cfg.BeforeConnect = fault.BeforeConnect
	var terminated atomic.Int64
	pool := poolLosingASlotReadAfterTheDrop(t, f, fault, &terminated)

	err := decode.DropSlot(t.Context(), cfg, pool, slot.Name())

	require.NoError(t, err)
	assert.Equal(t, int64(1), fault.DropsSent())
	assert.Equal(t, int64(1), terminated.Load(), "the first confirming read lost its backend")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	assert.False(t, found)
	assert.False(t, f.publicationExists(t, slot.Name()))
}

// poolLosingASlotReadAfterTheDrop is a pool on the fixture's database whose
// first read of pg_replication_slots after fault has seen a drop sent has
// its backend terminated, from the fixture's own pool, before the read
// reaches the server, so that read fails as a connection lost under it.
func poolLosingASlotReadAfterTheDrop(t *testing.T, f slotFixture, fault *testutil.SlotDropFault, terminated *atomic.Int64) *pgxpool.Pool {
	t.Helper()
	pc, err := pgxpool.ParseConfig(f.cfg.URL)
	require.NoError(t, err)
	pc.ConnConfig.Tracer = slotReadTerminator{f: f, fault: fault, terminated: terminated}
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// slotReadTerminator is the tracer behind poolLosingASlotReadAfterTheDrop.
type slotReadTerminator struct {
	f          slotFixture
	fault      *testutil.SlotDropFault
	terminated *atomic.Int64
}

func (s slotReadTerminator) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if s.fault.DropsSent() == 0 || !strings.Contains(data.SQL, "pg_replication_slots") {
		return ctx
	}
	if !s.terminated.CompareAndSwap(0, 1) {
		return ctx
	}
	// pg_terminate_backend waits, up to its timeout in milliseconds, for
	// the backend to exit, so the read below finds its connection gone.
	var gone bool
	if err := s.f.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1, 10000)`, conn.PgConn().PID()).Scan(&gone); err != nil || !gone {
		s.terminated.Store(-1)
	}
	return ctx
}

func (slotReadTerminator) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

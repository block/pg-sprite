package migrate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// liveRetype is the statement the live runs below carry: int to bigint
// rewrites the table, so it routes to copy-and-swap.
const liveRetype = `
	ALTER TABLE {schema}.orders
		ALTER COLUMN qty TYPE bigint`

// A live run — one that streams the table's writes through a replication
// slot rather than blocking them — of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// dies right after its swap commits, before its done save. By then it has
// dropped its slot and publication, so it leaves a cutover row that still
// names them, the new table live, and the retained source on the volume.
// Running the same statement again live finishes it on a volume with one
// byte free (finishLiveSwappedRun).
func TestRunFinishesALiveRunsCommittedSwapWithoutDecoding(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(liveRetype))
	require.NoError(t, err)
	live := f.options()
	live.CopySwap.BlockWrites = ""
	crash := live
	var crashDials replicationDials
	crash.CopySwap.Connection.BeforeConnect = crashDials.count
	f.crashAfterSwap(t, st, crash)
	require.Positive(t, crashDials.n.Load(),
		"the control: the run that decoded dialled replication connections, and the count sees them")
	stopped := f.inspectRow(t)
	require.NotEmpty(t, stopped.SlotName, "the stopped run decoded through a slot")
	require.False(t, f.slotExists(t, stopped.SlotName), "the stopped run dropped its slot once the swap committed")

	f.finishLiveSwappedRun(t, st, live, stopped, false)
}

// The same live run stopped between its swap's commit and the drop of its
// slot: once the catalog shows the swap committed, every replication
// connection the run dials is refused, so it cannot reach the server to
// drop the slot, and fails with the slot and publication standing and the
// row in cutover. The rerun on a one-byte volume dials one replication
// connection to drop that slot, and its publication with it, and decodes
// nothing (finishLiveSwappedRun).
func TestRunFinishesALiveRunsCommittedSwapWhoseSlotOutlivedIt(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(liveRetype))
	require.NoError(t, err)
	live := f.options()
	live.CopySwap.BlockWrites = ""

	first := live
	refuse := refuseReplicationAfterSwap{pool: f.pool, old: pgx.Identifier{f.schema, schemachange.OldName(f.schema, "orders")}.Sanitize()}
	first.CopySwap.Connection.BeforeConnect = refuse.dial
	v, err := Run(t.Context(), f.pool, st, first)
	require.Error(t, err)
	require.Equal(t, verdict.OutcomeFailed, v.Outcome)
	require.Positive(t, refuse.refused.Load(), "the run's drop of its slot dialled a replication connection and was refused")
	stopped := f.inspectRow(t)
	require.Equal(t, checkpoint.PhaseCutover, stopped.Phase)
	require.NotEmpty(t, stopped.SlotName, "the stopped run decoded through a slot")
	require.True(t, f.slotExists(t, stopped.SlotName), "the slot outlived the committed swap")
	require.True(t, f.publicationExists(t, stopped.PublicationName), "the publication outlived the committed swap")
	require.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")),
		"the swap committed and the retained source is on the volume")

	f.finishLiveSwappedRun(t, st, live, stopped, true)
}

// The finish of a live run's committed swap creates no replication slot,
// so a cluster with every slot in use admits it. The same live run stops
// between its swap's commit and its slot's drop, as above, on a server
// allowed four slots; physical slots then take every slot the run's own
// left free. The rerun on a one-byte volume is admitted with no slot free
// and finishes, dropping the run's own slot, which frees one.
func TestRunFinishesALiveRunsCommittedSwapWithEverySlotInUse(t *testing.T) {
	f := newCopySwapFixtureOn(t, testutil.StartPostgresWithSettings(t,
		"wal_level=logical", "wal_sender_timeout=2s", "max_replication_slots=4"))
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(liveRetype))
	require.NoError(t, err)
	live := f.options()
	live.CopySwap.BlockWrites = ""

	first := live
	refuse := refuseReplicationAfterSwap{pool: f.pool, old: pgx.Identifier{f.schema, schemachange.OldName(f.schema, "orders")}.Sanitize()}
	first.CopySwap.Connection.BeforeConnect = refuse.dial
	_, err = Run(t.Context(), f.pool, st, first)
	require.Error(t, err)
	stopped := f.inspectRow(t)
	require.Equal(t, checkpoint.PhaseCutover, stopped.Phase)
	require.True(t, f.slotExists(t, stopped.SlotName), "the slot outlived the committed swap")
	f.fillReplicationSlots(t)

	f.finishLiveSwappedRun(t, st, live, stopped, true)
}

// A finish whose slot is already gone asks for no free slot either. The
// same live run dies right after its swap commits, having dropped its
// slot, on a server allowed four slots, and physical slots then take every
// one. The rerun on a one-byte volume is admitted and finishes without
// dialling a replication connection.
func TestRunFinishesALiveRunsCommittedSwapWhoseSlotIsGoneWithEverySlotInUse(t *testing.T) {
	f := newCopySwapFixtureOn(t, testutil.StartPostgresWithSettings(t,
		"wal_level=logical", "wal_sender_timeout=2s", "max_replication_slots=4"))
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(liveRetype))
	require.NoError(t, err)
	live := f.options()
	live.CopySwap.BlockWrites = ""
	f.crashAfterSwap(t, st, live)
	stopped := f.inspectRow(t)
	require.False(t, f.slotExists(t, stopped.SlotName), "the stopped run dropped its slot once the swap committed")
	f.fillReplicationSlots(t)

	f.finishLiveSwappedRun(t, st, live, stopped, false)
}

// fillReplicationSlots creates physical slots until every slot the server
// allows is in use, and drops them when the test ends.
func (f copySwapFixture) fillReplicationSlots(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `
			SELECT pg_drop_replication_slot(slot_name)
			FROM pg_replication_slots
			WHERE slot_name LIKE 'filler\_%'`)
		assert.NoError(t, err, "drop the filler slots")
	})
	var free int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT current_setting('max_replication_slots')::bigint - count(*)
		FROM pg_replication_slots`).Scan(&free))
	require.Positive(t, free, "the stopped run left room for the fillers")
	for i := range free {
		_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`SELECT pg_create_physical_replication_slot('filler_physical_%d')`, i))
		require.NoError(t, err)
	}
}

// The same live run stopped one step earlier: its swap committed and its
// slot was dropped, but the drop of its publication was refused — an
// event trigger in the test's database raises on DROP PUBLICATION — so the
// run failed with the publication left standing, the row in cutover, and
// the retained source on the volume. Once the trigger is disabled, the
// rerun on a one-byte volume drops that publication without decoding
// anything (finishLiveSwappedRun).
func TestRunFinishesALiveRunsCommittedSwapWhosePublicationOutlivedIt(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(liveRetype))
	require.NoError(t, err)
	live := f.options()
	live.CopySwap.BlockWrites = ""
	const trigger = "refuse_publication_drop"
	testutil.InstallEventTrigger(t, f.pool, testutil.DDLCommandStart, f.schema, trigger, `
		IF TG_TAG = 'DROP PUBLICATION' THEN
			RAISE EXCEPTION 'the test refuses to drop a publication';
		END IF;`)

	first := live
	var firstDials replicationDials
	first.CopySwap.Connection.BeforeConnect = firstDials.count
	v, err := Run(t.Context(), f.pool, st, first)
	require.ErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	require.Equal(t, verdict.OutcomeFailed, v.Outcome)
	require.Positive(t, firstDials.n.Load(),
		"the control: the run that decoded dialled replication connections, and the count sees them")
	stopped := f.inspectRow(t)
	require.Equal(t, checkpoint.PhaseCutover, stopped.Phase)
	require.NotEmpty(t, stopped.SlotName, "the stopped run decoded through a slot")
	require.False(t, f.slotExists(t, stopped.SlotName), "the slot was dropped before its publication")
	require.True(t, f.publicationExists(t, stopped.PublicationName), "the publication's drop was refused")
	require.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")),
		"the swap committed and the retained source is on the volume")
	testutil.DisableEventTrigger(t, f.pool, f.schema, trigger)

	f.finishLiveSwappedRun(t, st, live, stopped, false)
}

// finishLiveSwappedRun runs st again live, on a volume with one byte free,
// over the cutover row stopped a live run whose swap committed left, and
// asserts it finishes that run without decoding: the preflight sees the
// committed swap and asks for neither the copy's headroom nor the slot
// lag ceiling's WAL, and the run saves only done — no reconcile, no
// catch-up, no copy. It makes no slot and opens no stream: with no slot
// standing it dials no replication connection, and with slotStanding it
// dials only what dropping that slot takes. The table is the relation the
// swap put under its name, not one rebuilt, the stopped run's slot and
// publication are gone, and the retained source is dropped.
func (f copySwapFixture) finishLiveSwappedRun(t *testing.T, st statement.Statement, live Options, stopped checkpoint.Checkpoint, slotStanding bool) {
	t.Helper()
	require.Equal(t, stopped.SlotName, stopped.PublicationName)
	swappedIn := f.relationOID(t, "orders")
	again := live
	again.CopySwap.FreeDiskBytes = 1
	var dials replicationDials
	again.CopySwap.Connection.BeforeConnect = dials.count
	var saves savedPhases
	again.CopySwap.OnCheckpoint = saves.record
	v, err := Run(t.Context(), f.pool, st, again)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t).Phase)
	assert.Equal(t, []checkpoint.Phase{checkpoint.PhaseDone}, saves.phases(),
		"the resume saved only done: it reconciled no slot, caught nothing up, and copied nothing")
	if slotStanding {
		assert.EqualValues(t, 1, dials.n.Load(), "dropping the standing slot dialled one replication connection, the one free WAL sender the finish is asked for")
	} else {
		assert.Zero(t, dials.n.Load(), "the resume dialled no replication connection: it made no slot and opened no stream")
	}
	assert.Equal(t, swappedIn, f.relationOID(t, "orders"), "the resume kept the swapped-in table rather than building another")
	assert.False(t, f.slotExists(t, stopped.SlotName), "the stopped run's slot is gone")
	assert.False(t, f.publicationExists(t, stopped.PublicationName), "the stopped run's publication is gone")
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source was dropped")
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
	assert.EqualValues(t, 2500, f.rowCount(t, "orders"))
}

// replicationDials counts the replication-mode connections dialled
// through the dbconn.Config whose BeforeConnect is count. BeforeConnect
// runs before dbconn marks a connection for replication, so the count is
// taken once the connection is made, from the parameters it was made
// with.
type replicationDials struct {
	n atomic.Int64
}

func (d *replicationDials) count(_ context.Context, cc *pgx.ConnConfig) error {
	next := cc.AfterConnect
	cc.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		if cc.RuntimeParams["replication"] == "database" {
			d.n.Add(1)
		}
		if next == nil {
			return nil
		}
		return next(ctx, conn)
	}
	return nil
}

// refuseReplicationAfterSwap refuses every replication-mode connection
// dialled through the dbconn.Config whose BeforeConnect is dial once old,
// the retained source's qualified name, exists: the swap that renames the
// source to it has committed. A run stopped so finishes its cutover drain
// on a stream it dials before the swap, commits the swap, and then cannot
// dial the connection that drops its slot.
type refuseReplicationAfterSwap struct {
	pool    *pgxpool.Pool
	old     string
	refused atomic.Int64
}

func (r *refuseReplicationAfterSwap) dial(_ context.Context, cc *pgx.ConnConfig) error {
	next := cc.AfterConnect
	cc.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		if cc.RuntimeParams["replication"] == "database" {
			var swapped bool
			if err := r.pool.QueryRow(ctx, `SELECT pg_catalog.to_regclass($1) IS NOT NULL`, r.old).Scan(&swapped); err != nil {
				return fmt.Errorf("read whether the swap committed: %w", err)
			}
			if swapped {
				r.refused.Add(1)
				return errors.New("the test refuses replication connections once the swap committed")
			}
		}
		if next == nil {
			return nil
		}
		return next(ctx, conn)
	}
	return nil
}

// savedPhases records the phase of every checkpoint save a run reports
// through CopySwapOptions.OnCheckpoint, in order.
type savedPhases struct {
	mu    sync.Mutex
	saved []checkpoint.Phase
}

func (s *savedPhases) record(_ context.Context, cp checkpoint.Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = append(s.saved, cp.Phase)
	return nil
}

func (s *savedPhases) phases() []checkpoint.Phase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]checkpoint.Phase(nil), s.saved...)
}

// slotExists reports whether the server has a replication slot of name.
func (f copySwapFixture) slotExists(t *testing.T, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1
			FROM pg_replication_slots
			WHERE slot_name = $1)`, name).Scan(&exists))
	return exists
}

// publicationExists reports whether the fixture's database has a
// publication of name.
func (f copySwapFixture) publicationExists(t *testing.T, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1
			FROM pg_publication
			WHERE pubname = $1)`, name).Scan(&exists))
	return exists
}

// relationOID is the OID of the relation table in the fixture's schema.
func (f copySwapFixture) relationOID(t *testing.T, table string) uint32 {
	t.Helper()
	var oid uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`,
		pgx.Identifier{f.schema, table}.Sanitize()).Scan(&oid))
	return oid
}

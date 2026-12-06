package migrate

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	f.crashAfterSwap(t, st, live)
	stopped := f.inspectRow(t)
	require.NotEmpty(t, stopped.SlotName, "the stopped run decoded through a slot")
	require.False(t, f.slotExists(t, stopped.SlotName), "the stopped run dropped its slot once the swap committed")

	f.finishLiveSwappedRun(t, st, live, stopped)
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
	f.exec(t, `ALTER EVENT TRIGGER `+pgx.Identifier{f.schema + "_" + trigger}.Sanitize()+` DISABLE`)

	f.finishLiveSwappedRun(t, st, live, stopped)
}

// finishLiveSwappedRun runs st again live, on a volume with one byte free,
// over the cutover row stopped a live run whose swap committed left, and
// asserts it finishes that run without decoding: the preflight sees the
// committed swap and asks for neither the copy's headroom nor the slot
// lag ceiling's WAL, and the run saves only done — no reconcile, no
// catch-up, no copy — and dials no replication connection, so it neither
// makes a slot nor opens a stream. The stopped run's slot and publication
// are gone and the retained source is dropped.
func (f copySwapFixture) finishLiveSwappedRun(t *testing.T, st statement.Statement, live Options, stopped checkpoint.Checkpoint) {
	t.Helper()
	require.Equal(t, stopped.SlotName, stopped.PublicationName)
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
	assert.Zero(t, dials.n.Load(), "the resume dialled no replication connection: it made no slot and opened no stream")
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

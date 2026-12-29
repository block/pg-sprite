package schemachange_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here carry the events tree through retypeNote on a server
// that decodes WAL, so the Runner takes the live path: the stream follows
// the root's publication while the copy moves from leaf to leaf, and the
// application writes to the tree during the run. Comparing the retained
// old tree with the live one row by row is the oracle.

// liveTreeFixture is a runner fixture on a server with logical decoding,
// holding the events tree and its proof for a run that decodes WAL.
type liveTreeFixture struct {
	runnerFixture
	target preflight.CopySwapTarget
}

func newLiveTreeFixture(t *testing.T) liveTreeFixture {
	t.Helper()
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s")
	cfg := dbconn.Config{URL: testutil.NewDatabase(t, serverURL), MaxConns: 16}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := shadowFixture{cfg: cfg, pool: pool, schema: testutil.NewSchema(t, pool)}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	f.exec(t, eventsTree)
	target, err := preflight.CheckCopySwapTree(t.Context(), pool, f.schema, "events",
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	require.True(t, target.DecodesWAL(), "the run takes the live path")
	return liveTreeFixture{runnerFixture: runnerFixture{shadowFixture: f, store: store}, target: target}
}

// run carries the events tree through retypeNote with a fresh Runner over
// opts, keeping the old tree for the oracle.
func (f liveTreeFixture) run(t *testing.T, opts schemachange.RunOptions) (schemachange.Result, error) {
	t.Helper()
	opts.KeepOld = true
	return f.runner(t, opts).Run(t.Context(), f.pool, f.target, f.alter(t, retypeNote))
}

// note reads the note of the row with id.
func (f liveTreeFixture) note(t *testing.T, id int) string {
	t.Helper()
	var note string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT note FROM `+f.schema+`.events WHERE id = $1`, id).Scan(&note))
	return note
}

// hasRow reports whether the live tree holds a row with id.
func (f liveTreeFixture) hasRow(t *testing.T, id int) bool {
	t.Helper()
	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM `+f.schema+`.events WHERE id = $1)`, id).Scan(&exists))
	return exists
}

// assertLiveTreeDone checks a live tree run's outcome: the row is done,
// the slot is gone, every relation of the tree has the statement's shape,
// and the retained old tree and the live one hold the same rows.
func (f liveTreeFixture) assertLiveTreeDone(t *testing.T, result schemachange.Result) {
	t.Helper()
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, result.Shadow.ShadowOID, f.relationOID(t, "events"), "the shadow root is the live root")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, f.target.DecodingName())
	require.NoError(t, err)
	assert.False(t, found, "the slot is dropped once the swap committed")
	for _, name := range eventsRelations {
		assert.Equal(t, "text", f.columnType(t, name, "note"), "%s has the statement's shape", name)
	}
	testutil.AssertConverged(t, f.pool,
		testutil.RelationRef{Schema: f.schema, Table: schemachange.OldName(f.schema, "events")},
		testutil.RelationRef{Schema: f.schema, Table: "events"},
		testutil.ConvergeOptions{})
}

// treeWrites is an AfterCheckpoint hook that writes to the tree once, at
// the first save matching when, and records every save it was shown.
type treeWrites struct {
	f     liveTreeFixture
	when  func(checkpoint.Checkpoint) bool
	sql   []string
	mu    sync.Mutex
	done  bool
	saved []checkpoint.Checkpoint
}

func (w *treeWrites) hook(ctx context.Context, cp checkpoint.Checkpoint) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	cp.PartitionProgress = append([]checkpoint.PartitionProgress(nil), cp.PartitionProgress...)
	w.saved = append(w.saved, cp)
	if w.done || !w.when(cp) {
		return nil
	}
	w.done = true
	for _, sql := range w.sql {
		if _, err := w.f.pool.Exec(ctx, strings.ReplaceAll(sql, "%s", w.f.schema)); err != nil {
			return err
		}
	}
	return nil
}

// firstLeafCopied matches the copying save where events_low's copy is
// complete and events_high_a's has not begun.
func firstLeafCopied(cp checkpoint.Checkpoint) bool {
	return cp.Phase == checkpoint.PhaseCopying &&
		cp.PartitionProgress[0].Watermark.Complete() &&
		!cp.PartitionProgress[1].Watermark.Valid()
}

// midCopyWrites are made once events_low is copied and the other leaves
// are not: the catch-up must apply the change to events_low, since the
// copy is done with it, and leave the changes to events_high_b to the
// copy, which has yet to read it. Row 7 moves from events_low to
// events_high_b, which the stream delivers as a delete in one leaf and an
// insert in the other, each judged against its own leaf.
var midCopyWrites = []string{
	`UPDATE %s.events SET note = 'caught up' WHERE id = 500`,
	`UPDATE %s.events SET note = 'copied later' WHERE id = 2500`,
	`DELETE FROM %s.events WHERE id = 2990`,
	`UPDATE %s.events SET id = 2990, note = 'moved' WHERE id = 7`,
}

// One Run carries a partition tree that is being written from no row to
// done on the live path. Writes made once the first leaf is copied reach
// the live tree through the catch-up or through the copy, by leaf; writes
// made once the row says cutover, after the capture stopped, reach it
// only through the swap's drain, which judges them against a tree whose
// every leaf is copied. The drain's insert reuses id 7, which the move
// left free in events_low.
func TestRunnerCarriesALiveTreeFromNoRowToDone(t *testing.T) {
	f := newLiveTreeFixture(t)
	midCopy := &treeWrites{f: f, when: firstLeafCopied, sql: midCopyWrites}
	drained := &treeWrites{f: f, when: func(cp checkpoint.Checkpoint) bool { return cp.Phase == checkpoint.PhaseCutover }, sql: []string{
		`UPDATE %s.events SET note = 'drained' WHERE id = 1500`,
		`DELETE FROM %s.events WHERE id = 1501`,
		`INSERT INTO %s.events (id, note) VALUES (7, 'drained insert')`,
	}}
	hooks := func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if err := midCopy.hook(ctx, cp); err != nil {
			return err
		}
		return drained.hook(ctx, cp)
	}

	result, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: hooks})
	require.NoError(t, err)

	require.True(t, midCopy.done, "the writes were made while events_high_a was still to be copied")
	require.True(t, drained.done)
	f.assertLiveTreeDone(t, result)
	assert.Equal(t, "caught up", f.note(t, 500), "the catch-up applied the change to a copied leaf")
	assert.Equal(t, "copied later", f.note(t, 2500), "the copy read the change to a leaf it had yet to copy")
	assert.Equal(t, "moved", f.note(t, 2990), "the row moved between leaves is live in its new leaf")
	assert.Equal(t, "drained", f.note(t, 1500), "the drain carried the update made after the capture stopped")
	assert.False(t, f.hasRow(t, 1501), "the drain carried the delete")
	assert.Equal(t, "drained insert", f.note(t, 7), "the drain carried the insert into the key the moved row left free")
	assert.True(t, result.Verification.Clean())
}

// A live tree run stopped once its first leaf is copied resumes with a
// fresh Runner on the shadow tree and the slot the first run left. The
// stream reopens at the row's position, so the writes made between the
// stop and the resume, to a copied leaf and to one still to copy, are
// carried, and events_low is not copied again.
func TestRunnerResumesALiveTreeRunStoppedMidCopy(t *testing.T) {
	f := newLiveTreeFixture(t)
	first := &stopWhen{stop: firstLeafCopied}
	_, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: first.hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectRow(t, "events")
	require.Equal(t, f.target.DecodingName(), row.SlotName)
	_, found, err := decode.InspectSlot(t.Context(), f.pool, row.SlotName)
	require.NoError(t, err)
	require.True(t, found, "a stopped run leaves its slot for the resume")
	for _, sql := range midCopyWrites {
		f.exec(t, sql)
	}

	second := &stopWhen{}
	result, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: second.hook})
	require.NoError(t, err)

	f.assertLiveTreeDone(t, result)
	assert.Equal(t, row.ShadowTable, result.Shadow.ShadowTable, "the resumed run continued on the shadow tree the first built")
	assert.True(t, second.saved[0].PartitionProgress[0].Watermark.Complete(), "the resume began with events_low complete")
	assert.Equal(t, "caught up", f.note(t, 500), "the change to a copied leaf made while stopped was carried")
	assert.Equal(t, "moved", f.note(t, 2990))
	assert.False(t, result.Reconciled, "an intact slot is resumed, not reconciled")
}

// A live tree run whose slot was dropped while it was stopped is refused:
// reconciling a lost slot compares and recopies a plain table's landed
// chunks, and has no per-leaf form yet. The refusal writes nothing.
func TestRunnerRefusesToReconcileALiveTreeRunWhoseSlotWasDropped(t *testing.T) {
	f := newLiveTreeFixture(t)
	_, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: (&stopWhen{stop: firstLeafCopied}).hook})
	require.ErrorIs(t, err, errStopHere)
	stopped := f.inspectRow(t, "events")
	require.NoError(t, decode.DropSlot(t.Context(), f.cfg, f.pool, stopped.SlotName))

	_, err = f.run(t, schemachange.RunOptions{})
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	assert.Equal(t, stopped, f.inspectRow(t, "events"), "the refusal writes nothing")
}

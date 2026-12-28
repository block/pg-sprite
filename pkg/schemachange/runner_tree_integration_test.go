package schemachange_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// eventsRelations are the events tree's root and every partition at every
// depth, by name.
var eventsRelations = []string{"events", "events_high", "events_high_a", "events_high_b", "events_low"}

// runTree carries the events tree through alter with a fresh Runner over
// opts.
func (f runnerFixture) runTree(t *testing.T, alter string, opts schemachange.RunOptions) (schemachange.Result, error) {
	t.Helper()
	return f.runner(t, opts).Run(t.Context(), f.pool, f.proveTree(t, "events", 0), f.alter(t, alter))
}

// A Run carries a quiesced partition tree from no row to done. It builds
// the shadow tree from the statement, copies the three leaves one at a
// time into their shadow leaves, verifies each leaf pair, gates the tree,
// swaps it in under the source's names, and drops the retained tree. The
// row keeps each leaf's frontier and verdict in its partition progress
// and no table-wide watermark, since the roots hold no rows. The live
// tree has the statement's shape at every depth and all 3000 rows, and
// takes writes, since the fence went with the old tree.
func TestRunnerCarriesAQuiescedTreeFromNoRowToDone(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)

	result, err := f.runTree(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`, schemachange.RunOptions{})
	require.NoError(t, err)

	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.False(t, result.Checkpoint.Watermark.Valid(), "a tree's row keeps its frontiers per leaf alone")
	require.Len(t, result.Checkpoint.PartitionProgress, 3, "events_low, events_high_a, and events_high_b")
	for _, p := range result.Checkpoint.PartitionProgress {
		assert.True(t, p.Watermark.Complete(), "%s was copied through its whole key space", p.Partition)
		assert.True(t, p.Verified, "%s was verified", p.Partition)
	}
	assert.Equal(t, 6, result.Verification.Chunks, "each leaf's thousand rows is one full thousand-row chunk and the chunk past its last key")
	assert.EqualValues(t, 3000, result.Verification.Rows)
	assert.True(t, result.Verification.Clean())
	assert.True(t, result.OldTableDropped)
	assert.Equal(t, result.Shadow.ShadowOID, f.relationOID(t, "events"), "the shadow root is the live root")

	for _, name := range eventsRelations {
		assert.Equal(t, "text", f.columnType(t, name, "note"), "%s has the statement's shape", name)
		assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, name)), "the retained %s is dropped", name)
	}
	assert.EqualValues(t, 3000, f.rowCount(t, "events"))
	assert.Empty(t, f.fencedRelations(t), "no relation of the tree carries the fence")
	f.exec(t, `UPDATE %s.events_high_b SET note = 'written' WHERE id = 2500`)
}

// The row a tree run saves walks the leaves in the build's order: every
// leaf is copied through its whole key space before the first is verified,
// the row reaches PhaseVerifying once the last leaf's copy lands, and each
// leaf is marked verified in its own save before the cutover row. No save
// carries a table-wide watermark.
func TestRunnerSavesATreesProgressPerLeaf(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	var saved []checkpoint.Checkpoint
	opts := schemachange.RunOptions{AfterCheckpoint: func(_ context.Context, cp checkpoint.Checkpoint) error {
		cp.PartitionProgress = append([]checkpoint.PartitionProgress(nil), cp.PartitionProgress...)
		saved = append(saved, cp)
		return nil
	}}

	_, err := f.runTree(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`, opts)
	require.NoError(t, err)

	for _, cp := range saved {
		assert.False(t, cp.Watermark.Valid(), "the save in phase %s carries no table-wide watermark", cp.Phase)
	}
	verifying := savesIn(saved, checkpoint.PhaseVerifying)
	require.Len(t, verifying, 4, "the copy's end, then one save per verified leaf")
	for i, cp := range verifying {
		for j, p := range cp.PartitionProgress {
			assert.True(t, p.Watermark.Complete(), "save %d: %s is copied before any leaf is verified", i, p.Partition)
			assert.Equal(t, j < i, p.Verified, "save %d marks the first %d leaves verified, not %s", i, i, p.Partition)
		}
	}
	assert.Equal(t, []string{"events_low", "events_high_a", "events_high_b"}, partitionNames(verifying[0]))
	assert.Equal(t, checkpoint.PhaseCutover, saved[len(saved)-2].Phase)
}

// savesIn lists the saves made in phase, in order.
func savesIn(saved []checkpoint.Checkpoint, phase checkpoint.Phase) []checkpoint.Checkpoint {
	var in []checkpoint.Checkpoint
	for _, cp := range saved {
		if cp.Phase == phase {
			in = append(in, cp)
		}
	}
	return in
}

// partitionNames lists the partitions a row's progress names, in order.
func partitionNames(cp checkpoint.Checkpoint) []string {
	var names []string
	for _, p := range cp.PartitionProgress {
		names = append(names, p.Partition)
	}
	return names
}

// A tree run whose copy meets a value the new type will not hold stops on
// a data fault and is abandoned, as a plain table's is. One note in the
// last leaf, events_high_b, is longer than varchar(10) holds, so the
// fault comes after two leaves were copied: the shadow tree is dropped
// whole, the fence is off the root and every partition, no row remains,
// and the source tree keeps its shape and rows.
func TestRunnerAbandonsATreeRunOnADataFaultInItsLastLeaf(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	f.exec(t, `UPDATE %s.events SET note = 'eleven char' WHERE id = 2500`)

	_, err := f.runTree(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE varchar(10)`, schemachange.RunOptions{})
	var abandoned *schemachange.AbandonedError
	require.ErrorAs(t, err, &abandoned)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the abandoned error still unwraps to the server's: %v", err)
	assert.Equal(t, stringTooLong, pgErr.Code)

	assert.False(t, f.relationExists(t, schemachange.ShadowName(f.schema, "events")), "the shadow tree is dropped")
	assert.Empty(t, f.fencedRelations(t), "the fence is off the root and every partition")
	_, err = f.store.Inspect(t.Context(), f.schema, "events")
	assert.ErrorIs(t, err, checkpoint.ErrNotFound, "no row remains")
	for _, name := range eventsRelations {
		assert.Equal(t, "character varying(20)", f.columnType(t, name, "note"), "%s keeps its shape", name)
	}
	assert.EqualValues(t, 3000, f.rowCount(t, "events"))
}

// A tree run that stopped cannot be resumed yet: the next Run meets the
// stopped run's row, and the shadow inspection a resume starts from
// refuses a tree's proof before anything is written. The row, the shadow
// tree, and the fence on every partition stay for the operator to discard.
func TestRunnerRefusesToResumeAStoppedTreeRun(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	stop := errors.New("stop after the first save")
	_, err := f.runTree(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`, schemachange.RunOptions{
		AfterCheckpoint: func(context.Context, checkpoint.Checkpoint) error { return stop },
	})
	require.ErrorIs(t, err, stop)
	stopped := f.inspectRow(t, "events")
	require.Equal(t, checkpoint.PhaseCopying, stopped.Phase)

	_, err = f.runTree(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`, schemachange.RunOptions{})
	assert.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)

	assert.Equal(t, stopped, f.inspectRow(t, "events"), "the refusal writes nothing")
	assert.True(t, f.relationExists(t, schemachange.ShadowName(f.schema, "events")), "the shadow tree stays")
	assert.Equal(t, eventsRelations, f.fencedRelations(t), "the fence stays on the root and every partition")
}

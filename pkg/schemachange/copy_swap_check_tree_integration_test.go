package schemachange_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// eventsShadowLeaves are the shadow tree's leaves for the events tree, by
// the names the build gives them.
func (f shadowFixture) eventsShadowLeaves() []string {
	return []string{
		schemachange.ShadowName(f.schema, "events_low"),
		schemachange.ShadowName(f.schema, "events_high_a"),
		schemachange.ShadowName(f.schema, "events_high_b"),
	}
}

// treeShape is the shape proof the tree's resume-aware preflight hands
// MeasureResumeHeld for the events tree.
func (f runnerFixture) treeShape(t *testing.T) preflight.CopySwapShape {
	t.Helper()
	role, err := preflight.CheckPrivileges(t.Context(), f.pool, f.schema, "events",
		preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err)
	shape, err := preflight.CheckCopySwapTreeShape(t.Context(), f.pool, f.schema, "events", role, 0)
	require.NoError(t, err)
	require.True(t, shape.Tree())
	return shape
}

// A stopped tree run holds its rows in the shadow leaves: the shadow root
// is a partitioned table with no storage of its own. The resume measure
// sums the whole shadow tree, so it reports exactly what the three shadow
// leaves take, heap, indexes, and TOAST, and the disk check asks the
// resume only for what is left to grow.
func TestMeasureResumeHeldSumsAStoppedTreeRunsShadowLeaves(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	stop := &stopWhen{stop: func(cp checkpoint.Checkpoint) bool {
		return cp.Phase == checkpoint.PhaseCopying && cp.PartitionProgress[0].Watermark.Complete()
	}}
	_, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: stop.hook})
	require.ErrorIs(t, err, errStopHere)
	var want int64
	for _, leaf := range f.eventsShadowLeaves() {
		want += f.totalRelationSize(t, leaf)
	}
	require.Positive(t, f.totalRelationSize(t, schemachange.ShadowName(f.schema, "events_low")), "the copied leaf has rows")

	held, err := schemachange.MeasureResumeHeld(t.Context(), f.pool, f.store, f.treeShape(t), false)
	require.NoError(t, err)

	assert.Equal(t, preflight.CopySwapHeld{ShadowBytes: want}, held)
}

// The tree's front door runs the route's whole preflight for a tree root:
// the target it mints reports Tree and resumes the stopped run, and a
// plain table is not a tree, so it is refused with ErrNotPartitionTree
// rather than proven as one.
func TestCheckCopySwapTreeMintsATreeTargetAndRefusesAPlainTable(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	f.createOrders(t)
	require.NoError(t, f.store.Ensure(t.Context()))
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	target, err := schemachange.CheckCopySwapTree(t.Context(), f.pool, f.store, f.schema, "events", env, schemachange.CopySwapResume)
	require.NoError(t, err)
	assert.True(t, target.Tree())
	result, err := f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, retypeNote))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)

	_, err = schemachange.CheckCopySwapTree(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	assert.ErrorIs(t, err, preflight.ErrNotPartitionTree)
}

// The tree's front door holds the tree to the leaf ceiling the caller
// passes: the events tree has three leaves, so a ceiling of two refuses it
// as copy-and-swap-partition-count.
func TestCheckCopySwapTreeHoldsTheTreeToTheLeafCeiling(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	env := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk, MaxPartitions: 2}

	_, err := schemachange.CheckCopySwapTree(t.Context(), f.pool, f.store, f.schema, "events", env, schemachange.CopySwapRestart)

	assert.Equal(t, preflight.CopySwapCausePartitionCount, preflight.CopySwapRefusalCauseOf(err))
}

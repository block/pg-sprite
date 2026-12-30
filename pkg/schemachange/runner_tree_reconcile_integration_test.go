package schemachange_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// stopAndLoseSlot runs the events tree until stop matches a save, then
// drops the slot the stopped run left, as an operator or a server losing
// it would. It returns the row the stop left.
func (f liveTreeFixture) stopAndLoseSlot(t *testing.T, stop func(checkpoint.Checkpoint) bool) checkpoint.Checkpoint {
	t.Helper()
	_, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: (&stopWhen{stop: stop}).hook})
	require.ErrorIs(t, err, errStopHere)
	stopped := f.inspectRow(t, "events")
	require.NoError(t, decode.DropSlot(t.Context(), f.cfg, f.pool, stopped.SlotName))
	return stopped
}

// A live tree run whose slot was dropped while it was stopped, once
// events_low was copied, reconciles leaf by leaf on its resume. The writes
// made while the slot was gone reached no stream: the update to
// events_low, which had landed, is found by events_low's recopy pass and
// recopied; the leaves still to copy had nothing landed, so they get no
// pass, and their copy reads the update to events_high_b and the row moved
// into it. The run goes on to done on the new slot.
func TestRunnerReconcilesALiveTreeRunWhoseSlotWasDroppedMidCopy(t *testing.T) {
	f := newLiveTreeFixture(t)
	f.stopAndLoseSlot(t, firstLeafCopied)
	for _, sql := range midCopyWrites {
		f.exec(t, sql)
	}

	resumed := &stopWhen{}
	result, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: resumed.hook})
	require.NoError(t, err)

	f.assertLiveTreeDone(t, result)
	assert.True(t, result.Reconciled)
	assert.Equal(t, checkpoint.PhaseCopying, resumed.saved[0].Phase, "the reconciled row resumes the copy, since two leaves have keys to land")
	require.Len(t, result.LeafReconciliations, 3, "one outcome per leaf, in the build's order")
	assert.NotEmpty(t, result.LeafReconciliations[0].Repairs, "events_low's chunk holding the update made while the slot was gone is recopied")
	assert.Zero(t, result.LeafReconciliations[1].Report.Chunks, "events_high_a had nothing landed to compare")
	assert.Zero(t, result.LeafReconciliations[2].Report.Chunks, "events_high_b had nothing landed to compare")
	assert.Equal(t, "caught up", f.note(t, 500))
	assert.Equal(t, "copied later", f.note(t, 2500))
	assert.Equal(t, "moved", f.note(t, 2990))
}

// A live tree run whose slot was dropped while it was verifying, with
// every leaf copied and the first verified, reconciles every leaf: each
// leaf's recopy pass finds the chunk an update made while the slot was
// gone left behind, and recopies it. The reconciled row catches up, since
// every leaf's copy is complete, and marks no leaf verified, since a
// recopy changed every leaf's shadow; the run verifies all three again.
func TestRunnerReconcilesALiveTreeRunWhoseSlotWasDroppedWhileVerifying(t *testing.T) {
	f := newLiveTreeFixture(t)
	f.stopAndLoseSlot(t, func(cp checkpoint.Checkpoint) bool {
		return cp.Phase == checkpoint.PhaseVerifying && cp.PartitionProgress[0].Verified
	})
	f.exec(t, `UPDATE %s.events SET note = 'while lost' WHERE id IN (500, 1500, 2500)`)

	resumed := &stopWhen{}
	result, err := f.run(t, schemachange.RunOptions{AfterCheckpoint: resumed.hook})
	require.NoError(t, err)

	f.assertLiveTreeDone(t, result)
	assert.True(t, result.Reconciled)
	reconciled := resumed.saved[0]
	assert.Equal(t, checkpoint.PhaseCatchingUp, reconciled.Phase)
	for _, leaf := range reconciled.PartitionProgress {
		assert.True(t, leaf.Watermark.Complete(), "%s keeps its complete frontier", leaf.Partition)
		assert.False(t, leaf.Verified, "%s is verified again after its recopy", leaf.Partition)
	}
	require.Len(t, result.LeafReconciliations, 3)
	for i, outcome := range result.LeafReconciliations {
		assert.Len(t, outcome.Repairs, 1, "leaf %d's one updated chunk is recopied", i)
	}
	assert.Len(t, savesIn(resumed.saved, checkpoint.PhaseVerifying), 4, "the copy's end, then one save per leaf verified again")
	for _, id := range []int{500, 1500, 2500} {
		assert.Equal(t, "while lost", f.note(t, id))
	}
}

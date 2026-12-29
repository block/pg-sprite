package schemachange_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// stopWhen is an AfterCheckpoint hook that stops the run at the first save
// stop matches, and records every save it was shown.
type stopWhen struct {
	stop  func(checkpoint.Checkpoint) bool
	mu    sync.Mutex
	saved []checkpoint.Checkpoint
}

func (s *stopWhen) hook(_ context.Context, cp checkpoint.Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp.PartitionProgress = append([]checkpoint.PartitionProgress(nil), cp.PartitionProgress...)
	s.saved = append(s.saved, cp)
	if s.stop != nil && s.stop(cp) {
		return errStopHere
	}
	return nil
}

// xmins lists the distinct transaction IDs that wrote the rows of table,
// so a test can tell whether the rows were written again.
func (f shadowFixture) xmins(t *testing.T, table string) string {
	t.Helper()
	var xmins string
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT string_agg(DISTINCT xmin::text, ',' ORDER BY xmin::text) FROM `+pgx.Identifier{f.schema, table}.Sanitize()).Scan(&xmins))
	return xmins
}

// assertTreeDone checks that the events tree has the statement's shape at
// every depth with all 3000 rows, and that no relation of it is fenced.
func (f runnerFixture) assertTreeDone(t *testing.T, result schemachange.Result) {
	t.Helper()
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	for _, name := range eventsRelations {
		assert.Equal(t, "text", f.columnType(t, name, "note"), "%s has the statement's shape", name)
	}
	assert.EqualValues(t, 3000, f.rowCount(t, "events"))
	assert.Empty(t, f.fencedRelations(t), "no relation of the tree carries the fence")
}

// A tree run stopped once its first leaf's copy was complete resumes on
// the shadow tree it built, from each leaf's own frontier: events_low,
// already copied, is not written again, so its rows keep the transaction
// IDs the first run wrote them with, and the second run's first save
// already has events_low complete.
func TestRunnerResumesATreeRunStoppedMidCopy(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	first := &stopWhen{stop: func(cp checkpoint.Checkpoint) bool {
		return cp.Phase == checkpoint.PhaseCopying && cp.PartitionProgress[0].Watermark.Complete()
	}}
	_, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: first.hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectRow(t, "events")
	require.Equal(t, checkpoint.PhaseCopying, row.Phase)
	require.False(t, row.PartitionProgress[1].Watermark.Valid(), "events_high_a had not started")
	copied := f.xmins(t, schemachange.ShadowName(f.schema, "events_low"))

	second := &stopWhen{}
	result, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: second.hook})
	require.NoError(t, err)

	f.assertTreeDone(t, result)
	assert.True(t, second.saved[0].PartitionProgress[0].Watermark.Complete(), "the resume began with events_low complete")
	assert.Equal(t, copied, f.xmins(t, "events_low"), "events_low's rows were not copied again")
}

// A tree run stopped after its first leaf was verified resumes without
// copying again, and verifies every leaf again, the one already marked
// verified included: a leaf's proof lives in memory only, and the tree
// gate needs one for each leaf.
func TestRunnerResumesATreeRunStoppedWhileVerifying(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	first := &stopWhen{stop: func(cp checkpoint.Checkpoint) bool {
		return cp.Phase == checkpoint.PhaseVerifying && cp.PartitionProgress[0].Verified
	}}
	_, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: first.hook})
	require.ErrorIs(t, err, errStopHere)

	second := &stopWhen{}
	result, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: second.hook})
	require.NoError(t, err)

	f.assertTreeDone(t, result)
	assert.Empty(t, savesIn(second.saved, checkpoint.PhaseCopying), "nothing was copied again")
	assert.Len(t, savesIn(second.saved, checkpoint.PhaseVerifying), 3, "each of the three leaves was verified again")
	assert.Equal(t, 6, result.Verification.Chunks, "the resumed run verified every leaf's whole key space")
}

// A tree run whose swap committed while its row still said cutover is
// finished by the next Run: the catalog shows the shadow root live, the
// row's proof names every partition the old root kept, and the old tree
// is dropped with each of them.
func TestRunnerFinishesATreeSwapThatCommittedUnderACutoverRow(t *testing.T) {
	f := newRunnerFixture(t)
	s := f.stageEventsTree(t)
	proof, err := json.Marshal(s.built)
	require.NoError(t, err)
	var progress []checkpoint.PartitionProgress
	for _, leaf := range s.built.Leaves() {
		progress = append(progress, checkpoint.PartitionProgress{Partition: leaf.SourceTable(), Watermark: copier.NewWatermark(1<<63 - 1), Verified: true})
	}
	require.NoError(t, f.store.Ensure(t.Context()))
	require.NoError(t, f.store.Save(t.Context(), s.lock, checkpoint.Checkpoint{
		Schema:            f.schema,
		Table:             "events",
		ShadowTable:       s.built.ShadowTable(),
		SourceFingerprint: s.built.SourceFingerprint(),
		TargetFingerprint: s.built.TargetFingerprint(),
		Phase:             checkpoint.PhaseCutover,
		ShadowProof:       proof,
		Statement:         f.alter(t, retypeNote).SQL(),
		PartitionProgress: progress,
	}))
	_, err = f.cutoverTree(t, s, schemachange.CutoverOptions{})
	require.NoError(t, err)
	require.NoError(t, s.lock.Release(t.Context()))

	result, err := f.runTree(t, retypeNote, schemachange.RunOptions{})
	require.NoError(t, err)

	assert.True(t, result.FinishedEarlierSwap)
	assert.True(t, result.OldTableDropped)
	f.assertTreeDone(t, result)
	for _, name := range eventsRelations {
		assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, name)), "the retained %s is dropped", name)
	}
}

// A leaf dropped and created again under its name and bound while its run
// was stopped still pairs with its shadow leaf by name, but holds rows the
// stopped copy never read. Its OID differs from the one the row's proof
// records, so the resume refuses with partition-tree-drift, naming the leaf
// gone and added, and writes nothing.
func TestRunnerRefusesToResumeATreeWhosePartitionWasReplaced(t *testing.T) {
	f := newRunnerFixture(t)
	f.exec(t, eventsTree)
	first := &stopWhen{stop: func(cp checkpoint.Checkpoint) bool { return cp.Phase == checkpoint.PhaseCopying }}
	_, err := f.runTree(t, retypeNote, schemachange.RunOptions{AfterCheckpoint: first.hook})
	require.ErrorIs(t, err, errStopHere)
	stopped := f.inspectRow(t, "events")
	f.exec(t, `DROP TABLE %s.events_high_b`)
	f.exec(t, `
		CREATE TABLE %s.events_high_b PARTITION OF %s.events_high
			FOR VALUES FROM (2000) TO (3000)`)

	_, err = f.runTree(t, retypeNote, schemachange.RunOptions{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, f.schema+".events_high_b gone")
	assert.ErrorContains(t, err, f.schema+".events_high_b added")
	assert.Equal(t, stopped, f.inspectRow(t, "events"), "the refusal writes nothing")
}

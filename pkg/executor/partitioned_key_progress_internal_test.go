package executor

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// keyOutcome is what a background AddPartitionedKeyAsStep returned.
type keyOutcome struct {
	rep PartitionedKeyReport
	err error
}

// stallAndCancelLeafBuild runs AddPartitionedKeyAsStep on the fixture's
// events with a tracker while an open REPEATABLE READ transaction holds
// leafName's key build in its wait for older snapshots. It requires the
// step's statement to be that leaf's build, with the server's progress,
// then stops the build with Tracker.CancelBuild and returns what the run
// returned and the release of the blocking transaction.
func (f keyFixture) stallAndCancelLeafBuild(t *testing.T, leafName string) (out keyOutcome, release func()) {
	t.Helper()
	leaf := f.leaf(t, "events", leafName)
	index := derivedPartitionIndexName("events_pkey", leaf.oid)

	blocker, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var one int
	require.NoError(t, blocker.QueryRow(t.Context(), "SELECT 1").Scan(&one))
	released := false
	release = func() {
		if !released {
			released = true
			require.NoError(t, blocker.Rollback(context.WithoutCancel(t.Context())))
		}
	}
	t.Cleanup(release)

	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	tracker.Start(1, progress.OperationBrief)
	done := make(chan keyOutcome, 1)
	go func() {
		rep, err := f.addAt(t, addEventsPrimaryKey, RunStep{Tracker: tracker, Step: 1})
		done <- keyOutcome{rep: rep, err: err}
	}()
	require.Eventually(t, func() bool {
		snap, err := tracker.Progress(t.Context())
		if err != nil || snap.Detail.ServerPhase != waitingForOldSnapshots {
			return false
		}
		_, built := f.indexes(t, leafName)[index]
		return built
	}, time.Minute, 20*time.Millisecond, "the leaf's key build must reach its wait for older snapshots")

	snap, err := tracker.Progress(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, snap.Step)
	assert.Equal(t, progress.OperationConcurrentIndex, snap.Detail.Operation)
	assert.Equal(t, leafKeyIndexSQL(eventsPrimaryKey, leaf, index), snap.Detail.Statement)
	require.NotNil(t, snap.Detail.Work, "the server's progress of the build")

	require.NoError(t, tracker.CancelBuild(t.Context()))
	select {
	case out = <-done:
	case <-time.After(time.Minute):
		t.Fatal("the cancelled build did not return")
	}
	require.ErrorIs(t, out.err, ErrCancelledExternally)
	assert.Equal(t, CodeInvalidIndexOwnLeftover, OutcomeCode(out.err))
	assert.False(t, f.indexes(t, leafName)[index].indexValid, "the cancelled build leaves its index invalid")
	assert.True(t, out.rep.Changed, "a build began, which commits as it goes")
	require.ErrorIs(t, tracker.CancelBuild(t.Context()), progress.ErrNoActiveBuild,
		"once the build has returned the tracker must not signal its backend again")
	return out, release
}

// A leaf's concurrent unique build, run as a step of the caller's run by
// AddPartitionedKeyAsStep, is visible on the run's tracker while it runs,
// as the step's statement with the server's progress of the build, and
// Tracker.CancelBuild stops it. An open REPEATABLE READ transaction holds
// the build in its wait for older snapshots, so it is still running when
// the test looks. The cancel leaves the build's invalid index, coded
// invalid-index-own-leftover, and the run reports Changed with no leaf
// given its key; a rerun removes the index and builds the key.
func TestAddPartitionedKeyAsStepReportsAndCancelsALeafBuildOnTheTracker(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.events(t)

		out, release := f.stallAndCancelLeafBuild(t, "events_2026_01")
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, out.err, &invalidErr)
		assert.Empty(t, out.rep.Leaves, "no leaf got its constraint")
		assert.Empty(t, f.keyConstraints(t, "events"), "the parent has no key")

		release()
		rep, err := f.add(t, addEventsPrimaryKey)
		require.NoError(t, err)
		f.requireAdopted(t, rep, "p")
	})
}

// events_2026_01 already has its key constraint, so the step finds it,
// builds nothing there, and moves on: the build the tracker shows, and
// CancelBuild stops, is events_2026_02's, the one that runs.
func TestAddPartitionedKeyAsStepReportsOnlyTheLeafBuildThatRuns(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.events(t)
		_, err := ensureLeafKey(t.Context(), f.pool, eventsPrimaryKey, f.leaf(t, "events", "events_2026_01"), leafKeyBudget)
		require.NoError(t, err)

		f.stallAndCancelLeafBuild(t, "events_2026_02")
	})
}

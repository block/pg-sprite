package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/verdict"
)

// pgCancelMidBuild runs the pt150 unique build through pool and, while the
// build of partition's index waits for the held snapshot, cancels that
// build's statement the way an operator does: pg_cancel_backend on the
// backend pg_stat_progress_create_index reports for it. The caller's
// context stays live. It returns how long the build took to return after
// the cancel, and the build's error.
func pgCancelMidBuild(t *testing.T, f partitionedFixture, pool *pgxpool.Pool, partition string) (time.Duration, error) {
	t.Helper()
	return runAndStop(t, func(ctx context.Context) error {
		_, err := executor.BuildPartitionedIndex(ctx, f.cfg, pool, mustPreflight(t, pool, f.schema, "pt150"), pt150UniqueIndex(f.schema), buildBudget)
		return err
	}, f.buildWaitsForSnapshots(t, partition), pgCancelBuildOf(t, f, partition))
}

// pgCancelBuildOf is a stop for runAndStop that cancels the concurrent
// build of partition's index with pg_cancel_backend.
func pgCancelBuildOf(t *testing.T, f partitionedFixture, partition string) func(context.CancelFunc) {
	t.Helper()
	partitionOID := f.tableOID(t, partition)
	return func(context.CancelFunc) {
		var signalled bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `
			SELECT pg_cancel_backend(pid) FROM pg_stat_progress_create_index
			 WHERE relid = $1`, partitionOID).Scan(&signalled))
		require.True(t, signalled, "the build's backend accepts the cancel")
	}
}

// trackerCancelMidBuild is pgCancelMidBuild with the cancel sent the way a
// host sends it: Tracker.CancelBuild on the tracker the build reports to.
func trackerCancelMidBuild(t *testing.T, f partitionedFixture, partition string) (time.Duration, error) {
	t.Helper()
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	return runAndStop(t, func(ctx context.Context) error {
		_, err := executor.BuildPartitionedIndexWithProgress(ctx, f.cfg, f.pool, mustPreflight(t, f.pool, f.schema, "pt150"), pt150UniqueIndex(f.schema), buildBudget, tracker)
		return err
	}, f.buildWaitsForSnapshots(t, partition), func(context.CancelFunc) {
		require.NoError(t, tracker.CancelBuild(t.Context()))
	})
}

// requireCancelledExternally asserts err is a partitioned build cancelled
// from outside, coded cancelled-externally, with the caller's context never
// ended, and returns its typed form.
func requireCancelledExternally(t *testing.T, err error) *executor.PartitionedIndexCancelError {
	t.Helper()
	cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](err)
	require.True(t, ok, "a build cancelled from outside reports what its cleanup removed and left: %v", err)
	assert.ErrorIs(t, err, executor.ErrCancelledExternally)
	assert.NotErrorIs(t, err, context.Canceled, "the caller's context never ended")
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "the caller's context never ended")
	assert.NoError(t, cancelled.Cause)
	assert.Equal(t, executor.CodeCancelledExternally, executor.OutcomeCode(err))
	return cancelled
}

// requireParentDroppedAndNewPartitionTakesDuplicates asserts what the
// cleanup after a stop leaves on pt150: no parent index, eu's invalid index
// kept for the rerun, and a partition created afterwards inheriting no
// index, so it takes the same key twice as the declared schema allows.
func requireParentDroppedAndNewPartitionTakesDuplicates(t *testing.T, f partitionedFixture, release func()) {
	t.Helper()
	assert.Zero(t, f.indexCount(t, "pt150"), "the parent's ON ONLY index is dropped")
	leaf, ok := f.indexesOn(t, "pt150_eu")[f.derived(t, "pt150_b_region_uq", "pt150_eu")]
	require.True(t, ok, "the eu partition's invalid index stays for the rerun")
	assert.False(t, leaf.valid)

	release()
	f.exec(t, `CREATE TABLE %[1]s.pt150_sa PARTITION OF %[1]s.pt150 FOR VALUES IN ('sa')`, f.schema)
	assert.Empty(t, f.indexesOn(t, "pt150_sa"), "the new partition inherits no index")
	assert.NoError(t, f.insertTwice(t, "sa"), "the new partition takes a key twice, as the declared schema allows")
}

// A host stops CREATE UNIQUE INDEX pt150_b_region_uq ON pt150 (b, region)
// with Tracker.CancelBuild while the eu partition's index is being built.
// The cancel ends the build's statement on a pool session; the table lock
// is held on a session of its own, which the cancel does not reach, so the
// build proves the lock held and drops the parent's ON ONLY index it
// created, which no partition index was attached to yet.
func TestBuildPartitionedIndexDropsTheParentItCreatedWhenTheTrackerCancelsIt(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)

		_, err := trackerCancelMidBuild(t, f, "pt150_eu")

		cancelled := requireCancelledExternally(t, err)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, cancelled.Removed)
		assert.Empty(t, cancelled.Remaining)
		assert.NoError(t, cancelled.Unwind)
		requireParentDroppedAndNewPartitionTakesDuplicates(t, f, release)
	})
}

// The same stop by an operator: pg_cancel_backend on the backend building
// eu's index. It cancels that backend's statement and leaves its
// connection, and the lock session, in place.
func TestBuildPartitionedIndexDropsTheParentItCreatedWhenItsBackendIsCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)

		_, err := pgCancelMidBuild(t, f, f.pool, "pt150_eu")

		cancelled := requireCancelledExternally(t, err)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, cancelled.Removed)
		assert.Empty(t, cancelled.Remaining)
		requireParentDroppedAndNewPartitionTakesDuplicates(t, f, release)
	})
}

// The transaction holding the snapshot also reads pt150_us, so it holds a
// lock the parent index's drop waits for. The pool's lock_timeout is a
// minute; an outside cancel leaves the caller's context running, so only
// the cleanup's own cap, counted from the cleanup's start, ends the wait:
// the build returns within the cap, leaves the parent's index, and names it
// with the DROP INDEX that removes it.
func TestBuildPartitionedIndexExternalCancelCleanupGivesWayToAHeldLock(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.cfg.URL, LockTimeout: time.Minute})
		require.NoError(t, err)
		t.Cleanup(slowLocks.Close)
		release := holdSnapshot(t, f, fmt.Sprintf(`SELECT count(*) FROM %s.pt150_us`, f.schema))

		var v verdict.Verdict
		elapsed, err := runAndStop(t, migrateBuild(t, f, slowLocks, nil, &v), f.buildWaitsForSnapshots(t, "pt150_eu"),
			pgCancelBuildOf(t, f, "pt150_eu"))

		cancelled := requireCancelledExternally(t, err)
		// The cleanup's cap is five seconds; the rest of the bound is the
		// cancelled partition build's own verdict and the interrupted
		// transaction's bounded rollback.
		assert.Less(t, elapsed, 12*time.Second, "the cleanup gives way within its cap, not the pool's minute-long lock_timeout")
		parent := pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()
		assert.Empty(t, cancelled.Removed)
		assert.Equal(t, []string{parent}, cancelled.Remaining)
		require.Error(t, cancelled.Unwind)
		assert.Contains(t, cancelled.Unwind.Error(), "ran out of its budget", "the cap, not a lock_timeout, ended the drop's wait")
		assert.Contains(t, err.Error(), "DROP INDEX "+parent, "the error names the statement that removes the index")
		requireCleanupField(t, v, executor.CodeCancelledExternally, f.schema, nil)

		release()
		f.exec(t, "DROP INDEX %s", parent)
		assert.Zero(t, f.indexCount(t, "pt150"))
	})
}

// After the tracker's cancel, running the same statement again creates the
// parent's index again, recovers eu's invalid index as debris, and builds
// every partition: the drop cost the rerun nothing it had to rebuild.
func TestBuildPartitionedIndexBuildsValidOnARerunAfterAnExternalCancel(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)
		_, err := trackerCancelMidBuild(t, f, "pt150_eu")
		require.Len(t, requireCancelledExternally(t, err).Removed, 1, "the cancel dropped the parent's index")
		release()

		rep := f.build(t, "pt150", pt150UniqueIndex(f.schema))

		assert.True(t, rep.ParentCreated, "the cancel dropped the parent's index, so the rerun creates it")
		var recovered []string
		for _, w := range rep.Worked {
			if w.RecoveredDebris {
				recovered = append(recovered, w.Table)
			}
		}
		assert.Equal(t, []string{"pt150_eu"}, recovered, "the rerun recovers the cancelled build's leftover on eu")
		f.requireCovered(t, "pt150", "pt150_b_region_uq", "pt150_eu", "pt150_us", "pt150_ap")
	})
}

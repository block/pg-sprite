package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
)

// waitingForOldSnapshotsOn reports whether the concurrent build of an index
// on any of the tables is in its wait for older snapshots.
func (f partitionedFixture) waitingForOldSnapshotsOn(t *testing.T, tables ...string) bool {
	t.Helper()
	oids := make([]uint32, 0, len(tables))
	for _, table := range tables {
		oids = append(oids, f.tableOID(t, table))
	}
	var waiting bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index
		                WHERE relid = ANY($1::oid[]) AND phase = 'waiting for old snapshots')`, oids).Scan(&waiting))
	return waiting
}

// The caller cancels the pt150 unique build while partition us waits for a
// session holding SHARE on it, after eu's index was built and attached to
// the parent's index. Dropping the parent's index would drop eu's with it, so
// the cleanup keeps the parent's index for the rerun to resume from, lists it
// as kept rather than as one it failed to remove, and leaves eu's index
// attached and valid.
func TestBuildPartitionedIndexKeepsTheParentOnceAPartitionIsAttachedWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		holder, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) })
		_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.pt150_us IN SHARE MODE`, f.schema))
		require.NoError(t, err)
		usOID := f.tableOID(t, "pt150_us")

		_, err = stopWhen(t, f, f.pool, "pt150", pt150UniqueIndex(f.schema), func() bool {
			var waiting bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `
				SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = $1 AND NOT granted)`, usOID).Scan(&waiting))
			return waiting
		}, func() {
			require.NoError(t, holder.Rollback(context.WithoutCancel(t.Context())))
		})

		cancelled := requireCancelled(t, err)
		parent := pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()
		assert.Empty(t, cancelled.Removed)
		assert.Equal(t, []string{parent}, cancelled.Kept)
		assert.Empty(t, cancelled.Remaining)
		assert.NoError(t, cancelled.Unwind)
		assert.Equal(t, 1, f.indexCount(t, "pt150"), "the parent's index stays")
		euIndex := f.derived(t, "pt150_b_region_uq", "pt150_eu")
		leaf, ok := f.indexesOn(t, "pt150_eu")[euIndex]
		require.True(t, ok, "eu's built index survives the cancel")
		assert.True(t, leaf.valid)
		assert.Equal(t, []string{euIndex}, f.attachedTo(t, "pt150_eu", "pt150_b_region_uq"), "eu's index stays attached to the parent's")
	})
}

// A build that is not unique removes nothing after the caller's cancel: its
// invalid parent index refuses no row on a partition created later, and the
// rerun resumes from it.
func TestBuildPartitionedIndexKeepsTheParentOfABuildThatIsNotUniqueWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		holdSnapshot(t, f, `SELECT 1`)
		stmt := fmt.Sprintf(`CREATE INDEX pt150_b_idx ON %s.pt150 (b)`, f.schema)

		_, err := stopWhen(t, f, f.pool, "pt150", stmt, func() bool { return f.waitingForOldSnapshotsOn(t, "pt150_eu") }, func() {})

		cancelled := requireCancelled(t, err)
		assert.Empty(t, cancelled.Removed)
		assert.Empty(t, cancelled.Kept)
		assert.Empty(t, cancelled.Remaining)
		assert.Equal(t, 1, f.indexCount(t, "pt150"), "the parent's index stays for the rerun")
	})
}

// An earlier run created the parent's ON ONLY index and stopped before any
// partition's (here, created by hand as that run would). The rerun resumes
// it, and the caller cancels the rerun while eu's index builds: the resumed
// index is the build's own as much as one it created, and nothing is
// attached under it, so the cleanup drops it.
func TestBuildPartitionedIndexDropsTheParentItResumedWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		f.exec(t, `CREATE UNIQUE INDEX pt150_b_region_uq ON ONLY %s.pt150 (b, region)`, f.schema)
		holdSnapshot(t, f, `SELECT 1`)

		_, err := cancelMidBuild(t, f, f.pool, "pt150_eu")

		cancelled := requireCancelled(t, err)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, cancelled.Removed)
		assert.Empty(t, cancelled.Kept)
		assert.Empty(t, cancelled.Remaining)
		assert.Zero(t, f.indexCount(t, "pt150"), "the resumed parent's index is dropped")
	})
}

// orders is partitioned by region and its partition orders_eu by hash of
// total, so the unique build gives orders_eu an ON ONLY index of its own and
// attaches it to the parent's only once both hash partitions have theirs.
// The caller cancels while a hash partition's index builds: neither ON ONLY
// index has anything attached under it, so the cleanup drops both, and a
// partition created later under either table inherits no index.
func TestBuildPartitionedIndexDropsTheIndexOfASubPartitionedPartitionWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %s.orders (
			    id     bigint NOT NULL,
			    region text NOT NULL,
			    total  int
			) PARTITION BY LIST (region)`, f.schema)
		f.exec(t, `
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
			    FOR VALUES IN ('eu')
			    PARTITION BY HASH (total)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.orders_eu_h0 PARTITION OF %[1]s.orders_eu FOR VALUES WITH (MODULUS 2, REMAINDER 0)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.orders_eu_h1 PARTITION OF %[1]s.orders_eu FOR VALUES WITH (MODULUS 2, REMAINDER 1)`, f.schema)
		stmt := fmt.Sprintf("CREATE UNIQUE INDEX orders_total_uq ON %s.orders (region, total)", f.schema)
		subIndex := f.derived(t, "orders_total_uq", "orders_eu")
		holdSnapshot(t, f, `SELECT 1`)

		_, err := stopWhen(t, f, f.pool, "orders", stmt, func() bool {
			return f.waitingForOldSnapshotsOn(t, "orders_eu_h0", "orders_eu_h1")
		}, func() {})

		cancelled := requireCancelled(t, err)
		assert.Equal(t, []string{
			pgx.Identifier{f.schema, "orders_total_uq"}.Sanitize(),
			pgx.Identifier{f.schema, subIndex}.Sanitize(),
		}, cancelled.Removed)
		assert.Empty(t, cancelled.Kept)
		assert.Empty(t, cancelled.Remaining)
		assert.Zero(t, f.indexCount(t, "orders"))
		assert.Zero(t, f.indexCount(t, "orders_eu"))
	})
}

// A host stops the pt150 unique build with Tracker.CancelBuild while eu's
// index builds, its own context still live. The partition's build fails
// cancelled-externally, and the cleanup runs as for the caller's cancel:
// the parent's index, with nothing attached, is dropped, so a partition
// created later inherits no unique index.
func TestBuildPartitionedIndexDropsTheParentItCreatedWhenAPartitionBuildIsCancelledFromOutside(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			_, err := executor.BuildPartitionedIndexWithProgress(t.Context(), f.cfg, f.pool, mustPreflight(t, f.pool, f.schema, "pt150"),
				pt150UniqueIndex(f.schema), buildBudget, tracker)
			done <- err
		}()
		require.Eventually(t, func() bool { return f.waitingForOldSnapshotsOn(t, "pt150_eu") },
			30*time.Second, 20*time.Millisecond, "eu's build must reach its wait for older snapshots")

		require.NoError(t, tracker.CancelBuild(t.Context()))
		var buildErr error
		select {
		case buildErr = <-done:
		case <-time.After(time.Minute):
			require.FailNow(t, "the cancelled build did not return")
		}

		assert.Equal(t, executor.CodeCancelledExternally, executor.OutcomeCode(buildErr))
		assert.ErrorIs(t, buildErr, executor.ErrCancelledExternally)
		assert.NotErrorIs(t, buildErr, context.Canceled, "the caller did not cancel")
		cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](buildErr)
		require.True(t, ok, "a build cancelled from outside reports what its cleanup removed: %v", buildErr)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, cancelled.Removed)
		assert.Zero(t, f.indexCount(t, "pt150"), "the parent's ON ONLY index is dropped")

		release()
		f.exec(t, `CREATE TABLE %[1]s.pt150_sa PARTITION OF %[1]s.pt150 FOR VALUES IN ('sa')`, f.schema)
		assert.Empty(t, f.indexesOn(t, "pt150_sa"), "the new partition inherits no index")
	})
}

package executor_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// pt150 creates pt150, partitioned by region, with three leaf partitions
// built in the order eu, us, ap, each holding 200 rows whose b is distinct
// within the partition, so a unique index on (b, region) builds on every
// one.
func (f partitionedFixture) pt150(t *testing.T) {
	t.Helper()
	f.exec(t, `CREATE TABLE %s.pt150 (id bigint NOT NULL, region text NOT NULL, b int NOT NULL) PARTITION BY LIST (region)`, f.schema)
	for _, region := range []string{"eu", "us", "ap"} {
		f.exec(t, `CREATE TABLE %[1]s.pt150_%[2]s PARTITION OF %[1]s.pt150 FOR VALUES IN ('%[2]s')`, f.schema, region)
		f.exec(t, `INSERT INTO %[1]s.pt150 SELECT g, '%[2]s', g FROM generate_series(1, 200) g`, f.schema, region)
	}
}

// insertTwice writes the same (b, region) twice into pt150 and returns the
// second write's error: nil unless a unique index on the key covers the
// region's partition.
func (f partitionedFixture) insertTwice(t *testing.T, region string) error {
	t.Helper()
	f.exec(t, `INSERT INTO %s.pt150 (id, region, b) VALUES (1000, '%s', -1)`, f.schema, region)
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.pt150 (id, region, b) VALUES (1001, '%s', -1)`, f.schema, region))
	return err
}

// pt150UniqueIndex is the statement every test here builds and stops.
func pt150UniqueIndex(schema string) string {
	return fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_region_uq ON %s.pt150 (b, region)`, schema)
}

// holdSnapshot opens a REPEATABLE READ transaction that runs query, so it
// holds a snapshot: every concurrent index build waits for it before it
// finishes, which keeps a partition's build in flight for as long as the
// test needs. The returned function rolls the transaction back.
func holdSnapshot(t *testing.T, f partitionedFixture, query string) func() {
	t.Helper()
	holder, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	_, err = holder.Exec(t.Context(), query)
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, holder.Rollback(context.WithoutCancel(t.Context())))
		}
	}
	t.Cleanup(release)
	return release
}

// stopWhen starts the build of stmt on pt150 through pool, waits until
// ready reports true, cancels the caller's context, runs afterCancel, and
// returns how long the build took to return after the cancel, and its
// error.
func stopWhen(t *testing.T, f partitionedFixture, pool *pgxpool.Pool, stmt string, ready func() bool, afterCancel func()) (time.Duration, error) {
	t.Helper()
	return runAndStop(t, func(ctx context.Context) error {
		_, err := executor.BuildPartitionedIndex(ctx, f.cfg, pool, mustPreflight(t, pool, f.schema, "pt150"), stmt, buildBudget)
		return err
	}, ready, func(cancel context.CancelFunc) {
		cancel()
		afterCancel()
	})
}

// runAndStop runs build until ready reports true, then runs stop, which is
// handed the cancel of build's context, and returns how long build took to
// return after stop began, and build's error.
func runAndStop(t *testing.T, build func(ctx context.Context) error, ready func() bool, stop func(cancel context.CancelFunc)) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var (
		wg       sync.WaitGroup
		buildErr error
		done     = make(chan struct{})
	)
	wg.Go(func() {
		defer close(done)
		buildErr = build(ctx)
	})
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return ready()
		}
	}, 30*time.Second, 20*time.Millisecond, "the build must reach the point the test stops it at")
	select {
	case <-done:
		wg.Wait()
		require.FailNow(t, "the build returned before the test stopped it", "%v", buildErr)
	default:
	}
	stopped := time.Now()
	stop(cancel)
	wg.Wait()
	return time.Since(stopped), buildErr
}

// migrateBuild is a build for runAndStop that runs the pt150 unique build
// through migrate.Run, the path the CLI and an embedding host take, so a
// test reads the failed verdict a host reads; it stores that verdict in v.
// The build reports to tracker when it is set.
func migrateBuild(t *testing.T, f partitionedFixture, pool *pgxpool.Pool, tracker *progress.Tracker, v *verdict.Verdict) func(ctx context.Context) error {
	t.Helper()
	st, err := statement.ParseOne(pt150UniqueIndex(f.schema))
	require.NoError(t, err)
	opts := migrate.DefaultOptions()
	opts.Connection = f.cfg
	opts.Budget.Concurrent = buildBudget
	opts.Progress = tracker
	return func(ctx context.Context) error {
		var err error
		*v, err = migrate.Run(ctx, pool, st, opts)
		return err
	}
}

// cancelMidBuild stops the pt150 unique build through pool while the build
// of partition's index waits for the held snapshot.
func cancelMidBuild(t *testing.T, f partitionedFixture, pool *pgxpool.Pool, partition string) (time.Duration, error) {
	t.Helper()
	return stopWhen(t, f, pool, pt150UniqueIndex(f.schema), f.buildWaitsForSnapshots(t, partition), func() {})
}

// buildWaitsForSnapshots reports, each time it is called, whether the
// concurrent build of partition's index is in its wait for older snapshots.
func (f partitionedFixture) buildWaitsForSnapshots(t *testing.T, partition string) func() bool {
	t.Helper()
	partitionOID := f.tableOID(t, partition)
	return func() bool {
		var waiting bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index
			                WHERE relid = $1 AND phase = 'waiting for old snapshots')`, partitionOID).Scan(&waiting))
		return waiting
	}
}

// requireCancelled asserts err is a caller's cancel of the partitioned
// build, coded cancelled-by-caller, and returns its typed form.
func requireCancelled(t *testing.T, err error) *executor.PartitionedIndexCancelError {
	t.Helper()
	cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](err)
	require.True(t, ok, "a cancelled build reports what its cleanup removed and left: %v", err)
	assert.ErrorIs(t, err, context.Canceled, "the caller's cancel is never masked")
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "the caller cancelled; no deadline of the caller ran out")
	assert.Equal(t, executor.CodeCancelledByCaller, executor.OutcomeCode(err))
	return cancelled
}

// The caller cancels CREATE UNIQUE INDEX pt150_b_region_uq ON pt150 (b,
// region) while the eu partition's index is being built. The build had
// created the parent's ON ONLY index, invalid but unique, and no partition
// index was attached to it yet, so after the cancel the build drops it.
// Left in place it would be cloned, valid and unique, onto every partition
// created later. The eu partition's invalid index stays for the rerun to
// recover as debris.
func TestBuildPartitionedIndexDropsTheParentItCreatedWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)

		_, err := cancelMidBuild(t, f, f.pool, "pt150_eu")

		cancelled := requireCancelled(t, err)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, cancelled.Removed)
		assert.Empty(t, cancelled.Remaining)
		assert.NoError(t, cancelled.Unwind)
		assert.Zero(t, f.indexCount(t, "pt150"), "the parent's ON ONLY index is dropped")
		leaf, ok := f.indexesOn(t, "pt150_eu")[f.derived(t, "pt150_b_region_uq", "pt150_eu")]
		require.True(t, ok, "the eu partition's invalid index stays for the rerun")
		assert.False(t, leaf.valid)

		release()
		f.exec(t, `CREATE TABLE %[1]s.pt150_sa PARTITION OF %[1]s.pt150 FOR VALUES IN ('sa')`, f.schema)
		assert.Empty(t, f.indexesOn(t, "pt150_sa"), "the new partition inherits no index")
		assert.NoError(t, f.insertTwice(t, "sa"), "the new partition takes a key twice, as the declared schema allows")
	})
}

// After the cancel above, running the same statement again finishes the
// build: it creates the parent's index again, proves the eu partition's
// invalid index abandoned, drops it and builds it again, and leaves the
// parent's index valid with every partition's attached.
func TestBuildPartitionedIndexBuildsValidOnARerunAfterACancel(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)
		_, err := cancelMidBuild(t, f, f.pool, "pt150_eu")
		require.Len(t, requireCancelled(t, err).Removed, 1, "the cancel dropped the parent's index")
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

// The transaction holding the snapshot also reads pt150_us, so it holds a
// lock the parent index's drop waits for: the drop locks every partition.
// The pool's lock_timeout is a minute, longer than the cleanup's cap, so the
// cap is what ends the wait: the build returns within the cap of the cancel
// instead of waiting for the lock, leaves the parent's index, and names it
// with the DROP INDEX that removes it, which an operator runs once the
// holder is gone.
func TestBuildPartitionedIndexCancelCleanupGivesWayToAHeldLock(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.cfg.URL, LockTimeout: time.Minute})
		require.NoError(t, err)
		t.Cleanup(slowLocks.Close)
		release := holdSnapshot(t, f, fmt.Sprintf(`SELECT count(*) FROM %s.pt150_us`, f.schema))

		var v verdict.Verdict
		elapsed, err := runAndStop(t, migrateBuild(t, f, slowLocks, nil, &v), f.buildWaitsForSnapshots(t, "pt150_eu"),
			func(cancel context.CancelFunc) { cancel() })

		cancelled := requireCancelled(t, err)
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
		requireCleanupField(t, v, executor.CodeCancelledByCaller, f.schema, nil)

		release()
		f.exec(t, "DROP INDEX %s", parent)
		assert.Zero(t, f.indexCount(t, "pt150"))
	})
}

// requireCleanupField asserts the failed verdict v of a stopped pt150 build
// carries code and, in partitioned_index_cleanup, the parent's ON ONLY
// index the stop left, with its table and the DROP INDEX that removes it,
// and nothing removed: the field a --json reader or a non-Go host reads
// instead of the detail. Each of extra is one more leftover after the
// parent's. The detail names the same statements.
func requireCleanupField(t *testing.T, v verdict.Verdict, code executor.Code, schema string, extra []verdict.PartitionedIndexLeftover) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(code), v.Code)
	assert.Nil(t, v.PartitionedIndexFault, "a stop is not a data fault")
	parent := pgx.Identifier{schema, "pt150_b_region_uq"}.Sanitize()
	want := append([]verdict.PartitionedIndexLeftover{
		{Index: parent, Table: pgx.Identifier{schema, "pt150"}.Sanitize(), Drop: "DROP INDEX " + parent},
	}, extra...)
	require.NotNil(t, v.PartitionedIndexCleanup, "the verdict carries what the stop left: %s", v.Detail)
	assert.Empty(t, v.PartitionedIndexCleanup.Removed)
	assert.Equal(t, want, v.PartitionedIndexCleanup.Remaining)
	assert.False(t, v.PartitionedIndexCleanup.Unverified)
	for _, l := range want {
		assert.Contains(t, v.Detail, l.Drop, "the detail and the field name the same statement")
	}
}

// A unique build stops on pt150_us's duplicate rows and unwinds, and its
// drop waits for a session holding pt150_ap. The caller cancels during that
// wait. The unwind runs on the cleanup context, which the cancel does not
// end, so once the holder is gone, within the cap, the drop is granted and
// the unwind removes everything: the cancel does not cut it short and leave
// the parent's unique index for new partitions to inherit.
func TestBuildPartitionedIndexFinishesItsDataFaultUnwindWhenCancelled(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		f.exec(t, `INSERT INTO %s.pt150 (id, region, b) VALUES (201, 'us', 7)`, f.schema)
		leftover := f.derived(t, "pt150_b_region_uq", "pt150_us")
		slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.cfg.URL, LockTimeout: time.Minute})
		require.NoError(t, err)
		t.Cleanup(slowLocks.Close)
		holder, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) })
		_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.pt150_ap IN ACCESS SHARE MODE`, f.schema))
		require.NoError(t, err)
		apOID := f.tableOID(t, "pt150_ap")

		elapsed, err := stopWhen(t, f, slowLocks, pt150UniqueIndex(f.schema), func() bool {
			var waiting bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `
				SELECT EXISTS (SELECT 1 FROM pg_locks
				                WHERE relation = $1 AND mode = 'AccessExclusiveLock' AND NOT granted)`, apOID).Scan(&waiting))
			return waiting
		}, func() {
			// Long enough for the cancel to have reached a drop that ran
			// on the caller's context.
			time.Sleep(time.Second)
			require.NoError(t, holder.Rollback(context.WithoutCancel(t.Context())))
		})

		assert.Less(t, elapsed, 12*time.Second)
		assert.Equal(t, executor.CodeDataFault, executor.OutcomeCode(err), "the rows outrank the cancel that came during the unwind")
		unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		assert.Empty(t, unwound.Remaining, "the cancel did not cut the unwind short: %v", unwound.Unwind)
		assert.Equal(t, []string{
			pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize(),
			pgx.Identifier{f.schema, leftover}.Sanitize(),
		}, unwound.Removed)
		for _, table := range []string{"pt150", "pt150_eu", "pt150_us", "pt150_ap"} {
			assert.Empty(t, f.indexesOn(t, table), "%s keeps no index of the stopped build", table)
		}
	})
}

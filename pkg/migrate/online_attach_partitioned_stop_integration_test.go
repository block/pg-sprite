package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests run the online attach of pt150_sa, itself partitioned, into
// pt150 through migrate.Run, and stop it while its index step builds the
// parent's unique index on pt150_sa. That build's ON ONLY index on pt150_sa
// is invalid while it runs, yet PostgreSQL clones it, valid and unique, onto
// every partition created under pt150_sa, so the attach drops it after a
// stop by the caller or from outside, and drops nothing once its table lock
// is lost. The failed verdict names what the cleanup removed or left in the
// same fields the partitioned index build's own verdict uses:
// partitioned_index_cancel and partitioned_index_lock_lost.

// pt150WithSa is pt150, list-partitioned by region with a unique index on
// (b, region) that backs no constraint, and pt150_sa, the table to attach
// for 'sa', itself partitioned by range of b into pt150_sa_low and
// pt150_sa_high, with 200 rows whose b is distinct and no index anywhere in
// its tree. pt150_sa_low has the lower OID, so the index step builds its
// index first.
const pt150WithSa = `
	CREATE TABLE %[1]s.pt150 (
	    id     bigint NOT NULL,
	    region text NOT NULL,
	    b      int NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.pt150_eu PARTITION OF %[1]s.pt150
	    FOR VALUES IN ('eu');
	CREATE UNIQUE INDEX pt150_b_region_uq ON %[1]s.pt150 (b, region);
	CREATE TABLE %[1]s.pt150_sa (
	    id     bigint NOT NULL,
	    region text NOT NULL,
	    b      int NOT NULL
	) PARTITION BY RANGE (b);
	CREATE TABLE %[1]s.pt150_sa_low PARTITION OF %[1]s.pt150_sa
	    FOR VALUES FROM (MINVALUE) TO (100);
	CREATE TABLE %[1]s.pt150_sa_high PARTITION OF %[1]s.pt150_sa
	    FOR VALUES FROM (100) TO (1000);
	INSERT INTO %[1]s.pt150_sa SELECT g, 'sa', g FROM generate_series(1, 200) g`

const attachPt150Sa = `
	ALTER TABLE %[1]s.pt150
	    ATTACH PARTITION pt150_sa
	    FOR VALUES IN ('sa')`

// pt150SaRun is one schema holding pt150WithSa, with the indexes the index
// step derives: pt150_sa's ON ONLY index (table) and pt150_sa_low's (leaf).
type pt150SaRun struct {
	pool   *pgxpool.Pool
	opts   migrate.Options
	schema string
	table  string
	leaf   string
}

func newPt150SaRun(t *testing.T, pool *pgxpool.Pool, url string) pt150SaRun {
	t.Helper()
	r := pt150SaRun{pool: pool, opts: runOptions(), schema: testutil.NewSchema(t, pool)}
	r.opts.Connection = dbconn.Config{URL: url}
	r.exec(t, pt150WithSa)
	r.table = "pt150_b_region_uq_p" + strconv.FormatUint(uint64(r.oid(t, "pt150_sa")), 10)
	r.leaf = r.table + "_p" + strconv.FormatUint(uint64(r.oid(t, "pt150_sa_low")), 10)
	return r
}

func (r pt150SaRun) exec(t *testing.T, sql string) {
	t.Helper()
	_, err := r.pool.Exec(t.Context(), fmt.Sprintf(sql, r.schema))
	require.NoError(t, err)
}

func (r pt150SaRun) oid(t *testing.T, table string) uint32 {
	t.Helper()
	var oid uint32
	require.NoError(t, r.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, pgx.Identifier{r.schema, table}.Sanitize()).Scan(&oid))
	return oid
}

func (r pt150SaRun) quoted(name string) string { return pgx.Identifier{r.schema, name}.Sanitize() }

// indexes maps each index on table to whether it is valid.
func (r pt150SaRun) indexes(t *testing.T, table string) map[string]bool {
	t.Helper()
	rows, err := r.pool.Query(t.Context(), `SELECT c.relname, i.indisvalid
		FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = $1::regclass`, r.quoted(table))
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]bool{}
	for rows.Next() {
		var name string
		var valid bool
		require.NoError(t, rows.Scan(&name, &valid))
		got[name] = valid
	}
	require.NoError(t, rows.Err())
	return got
}

// stalledPt150Sa is the attach run in the background, parked while the
// concurrent build of pt150_sa_low's index waits for blocker's snapshot.
type stalledPt150Sa struct {
	blocker pgx.Tx
	cancel  context.CancelFunc
	done    <-chan stoppedRun
}

type stoppedRun struct {
	v   verdict.Verdict
	err error
}

// stall holds a snapshot that takes no table lock, so every step before the
// index step runs, then runs the attach through migrate.Run on pool with
// opts, and returns once pt150_sa_low's build waits for that snapshot.
func (r pt150SaRun) stall(t *testing.T, pool *pgxpool.Pool, opts migrate.Options) stalledPt150Sa {
	t.Helper()
	blocker, err := r.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.WithoutCancel(t.Context())) })
	var one int
	require.NoError(t, blocker.QueryRow(t.Context(), "SELECT 1").Scan(&one))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan stoppedRun, 1)
	go func() {
		v, err := migrate.Run(ctx, pool, parseOne(t, fmt.Sprintf(attachPt150Sa, r.schema)), opts)
		done <- stoppedRun{v: v, err: err}
	}()
	low := r.oid(t, "pt150_sa_low")
	require.Eventually(t, func() bool {
		var waiting bool
		require.NoError(t, r.pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT 1 FROM pg_stat_progress_create_index
			                WHERE relid = $1 AND phase = 'waiting for old snapshots')`, low).Scan(&waiting))
		return waiting
	}, time.Minute, 20*time.Millisecond, "the attach's build of pt150_sa_low's index must reach its wait for older snapshots")
	return stalledPt150Sa{blocker: blocker, cancel: cancel, done: done}
}

// stop runs stop and returns how long the attach took to return after it,
// and what it returned.
func (s stalledPt150Sa) stop(t *testing.T, stop func()) (time.Duration, stoppedRun) {
	t.Helper()
	stopped := time.Now()
	stop()
	select {
	case out := <-s.done:
		return time.Since(stopped), out
	case <-time.After(time.Minute):
		require.FailNow(t, "the stopped attach did not return")
		return 0, stoppedRun{}
	}
}

// release ends the transaction the build waited for.
func (s stalledPt150Sa) release(t *testing.T) {
	t.Helper()
	require.NoError(t, s.blocker.Rollback(context.WithoutCancel(t.Context())))
}

// requireTableIndexDroppedThenRerunAttaches asserts what a stopped attach
// leaves and that the rerun finishes: no ON ONLY index on pt150_sa,
// pt150_sa_low's invalid index kept for the rerun, the table not attached,
// and a partition created under the table afterwards inheriting no index, so
// it takes the same key twice, as the declared schema allows. Once those rows
// are gone and the snapshot released, the same statement attaches the table
// with the index valid across its tree.
func requireTableIndexDroppedThenRerunAttaches(t *testing.T, r pt150SaRun, s stalledPt150Sa) {
	t.Helper()
	assert.Empty(t, r.indexes(t, "pt150_sa"), "the table's ON ONLY index is dropped")
	assert.Equal(t, map[string]bool{r.leaf: false}, r.indexes(t, "pt150_sa_low"), "the leaf's invalid index stays for the rerun")
	assert.Empty(t, partitionBoundOf(t, r.pool, r.schema, "pt150_sa"), "the table is not attached")

	r.exec(t, `CREATE TABLE %[1]s.pt150_sa_top PARTITION OF %[1]s.pt150_sa
	    FOR VALUES FROM (1000) TO (MAXVALUE)`)
	assert.Empty(t, r.indexes(t, "pt150_sa_top"), "the new partition inherits no index")
	r.exec(t, `INSERT INTO %[1]s.pt150_sa (id, region, b) VALUES (1000, 'sa', 5000)`)
	_, err := r.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.pt150_sa (id, region, b) VALUES (1001, 'sa', 5000)`, r.schema))
	assert.NoError(t, err, "the new partition takes a key twice")
	r.exec(t, `DELETE FROM %[1]s.pt150_sa WHERE b = 5000`)

	s.release(t)
	v, err := migrate.Run(t.Context(), r.pool, parseOne(t, fmt.Sprintf(attachPt150Sa, r.schema)), r.opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, "FOR VALUES IN ('sa')", partitionBoundOf(t, r.pool, r.schema, "pt150_sa"))
	assert.Equal(t, map[string]bool{r.table: true}, r.indexes(t, "pt150_sa"), "the rerun created the table's index again and finished it")
}

// requireCancelVerdict asserts out is the failed verdict of a stopped
// attach, coded code, whose partitioned_index_cancel says the cleanup
// removed pt150_sa's ON ONLY index, the same list the typed error carries.
func requireCancelVerdict(t *testing.T, r pt150SaRun, out stoppedRun, code executor.Code) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeFailed, out.v.Outcome)
	assert.Equal(t, string(code), out.v.Code)
	cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](out.err)
	require.True(t, ok, "the stopped attach reports what its cleanup removed and left: %v", out.err)
	assert.Equal(t, []string{r.quoted(r.table)}, cancelled.Removed)
	assert.Equal(t, &verdict.PartitionedIndexCancel{Removed: []string{r.quoted(r.table)}}, out.v.PartitionedIndexCancel)
	assert.Nil(t, out.v.PartitionedIndexLockLost)
}

// The attach is stopped while it builds pt150_sa_low's index for the
// parent's unique index: by the caller, by a host's Tracker.CancelBuild, and
// by an operator's pg_cancel_backend. pt150_sa's ON ONLY index had nothing
// attached under it yet, so after each stop the attach drops it, keeps the
// leaf's invalid index for the rerun, reports the stop's own code, and names
// the drop in partitioned_index_cancel; the rerun then attaches the table.
func TestRunDropsAnOnlineAttachsUniqueIndexWhenItsBuildIsStopped(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	t.Run("by the caller", func(t *testing.T) {
		r := newPt150SaRun(t, pool, url)
		s := r.stall(t, pool, r.opts)

		_, out := s.stop(t, s.cancel)

		requireCancelVerdict(t, r, out, executor.CodeCancelledByCaller)
		assert.ErrorIs(t, out.err, context.Canceled, "the caller's cancel is never masked")
		requireTableIndexDroppedThenRerunAttaches(t, r, s)
	})

	t.Run("by Tracker.CancelBuild", func(t *testing.T) {
		r := newPt150SaRun(t, pool, url)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		opts := r.opts
		opts.Progress = tracker
		s := r.stall(t, pool, opts)

		_, out := s.stop(t, func() { require.NoError(t, tracker.CancelBuild(t.Context())) })

		requireCancelVerdict(t, r, out, executor.CodeCancelledExternally)
		assert.ErrorIs(t, out.err, executor.ErrCancelledExternally)
		assert.NotErrorIs(t, out.err, context.Canceled, "the caller's context never ended")
		requireTableIndexDroppedThenRerunAttaches(t, r, s)
	})

	t.Run("by pg_cancel_backend", func(t *testing.T) {
		r := newPt150SaRun(t, pool, url)
		s := r.stall(t, pool, r.opts)
		low := r.oid(t, "pt150_sa_low")

		_, out := s.stop(t, func() {
			var signalled bool
			require.NoError(t, pool.QueryRow(t.Context(), `
				SELECT pg_cancel_backend(pid) FROM pg_stat_progress_create_index
				 WHERE relid = $1`, low).Scan(&signalled))
			require.True(t, signalled, "the build's backend accepts the cancel")
		})

		requireCancelVerdict(t, r, out, executor.CodeCancelledExternally)
		assert.ErrorIs(t, out.err, executor.ErrCancelledExternally)
		requireTableIndexDroppedThenRerunAttaches(t, r, s)
	})
}

// Once the build waits for it, the transaction holding the snapshot also
// reads pt150_sa_high, so it holds a lock the drop of pt150_sa's ON ONLY
// index waits for: the drop locks the table's whole tree. (Read earlier, it
// would hold up the attach's own bound proof instead.) The run's pool waits a
// minute for a lock, longer than the cleanup's cap, so the cap ends the wait:
// the attach returns within the cap of the caller's cancel, leaves the index,
// and names it in partitioned_index_cancel's remaining, which an operator
// removes with DROP INDEX once the holder is gone.
func TestRunNamesTheOnlineAttachsUniqueIndexItsCleanupCouldNotLock(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	r := newPt150SaRun(t, pool, url)
	slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, LockTimeout: time.Minute})
	require.NoError(t, err)
	t.Cleanup(slowLocks.Close)
	s := r.stall(t, slowLocks, r.opts)
	_, err = s.blocker.Exec(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.pt150_sa_high`, r.schema))
	require.NoError(t, err)

	elapsed, out := s.stop(t, s.cancel)

	// The cleanup's cap is five seconds; the rest of the bound is the
	// cancelled leaf build's own verdict and the interrupted transaction's
	// bounded rollback.
	assert.Less(t, elapsed, 12*time.Second, "the cleanup gives way within its cap, not the pool's minute-long lock_timeout")
	assert.Equal(t, string(executor.CodeCancelledByCaller), out.v.Code)
	cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](out.err)
	require.True(t, ok, "%v", out.err)
	assert.Equal(t, []string{r.quoted(r.table)}, cancelled.Remaining)
	require.Error(t, cancelled.Unwind, "the error says why the index remains")
	assert.Contains(t, cancelled.Unwind.Error(), "ran out of its budget", "the cap, not a lock_timeout or another failure, ended the drop's wait")
	assert.Equal(t, &verdict.PartitionedIndexCancel{Remaining: []string{r.quoted(r.table)}}, out.v.PartitionedIndexCancel)
	assert.Nil(t, out.v.PartitionedIndexLockLost)

	s.release(t)
	_, err = pool.Exec(t.Context(), "DROP INDEX "+r.quoted(r.table))
	require.NoError(t, err)
	assert.Empty(t, r.indexes(t, "pt150_sa"))
}

// While the attach builds pt150_sa_low's index, the session holding pt150's
// table lock is terminated. Once the lock's keepalive reports the loss, the
// leaf build is cancelled, and with no lock to exclude another run the attach
// drops nothing: pt150_sa's ON ONLY index and the leaf's invalid index stay.
// The verdict, coded invariant-violation, names both in
// partitioned_index_lock_lost with the statement that removes each, as the
// typed error does.
func TestRunNamesWhatAnOnlineAttachLeftWhenItsLockSessionIsTerminated(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	r := newPt150SaRun(t, pool, url)
	s := r.stall(t, pool, r.opts)

	_, out := s.stop(t, func() {
		holder, found, err := dbconn.LookupTableLockHolder(t.Context(), pool, r.schema, "pt150")
		require.NoError(t, err)
		require.True(t, found, "the attach holds pt150's table lock")
		var terminated bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_terminate_backend($1)`, holder.PID).Scan(&terminated))
		require.True(t, terminated)
	})
	s.release(t)

	assert.Equal(t, string(executor.CodeInvariantViolation), out.v.Code)
	assert.ErrorIs(t, out.err, dbconn.ErrTableLockLost)
	lost, ok := errors.AsType[*executor.PartitionedIndexLockLostError](out.err)
	require.True(t, ok, "the leftovers are typed: %v", out.err)
	assert.NoError(t, lost.ReadBack)
	require.Len(t, lost.Leftovers, 2, "%+v", lost.Leftovers)
	assert.Equal(t, &verdict.PartitionedIndexLockLost{Remaining: []verdict.PartitionedIndexLeftover{
		{Index: r.quoted(r.table), Table: r.quoted("pt150_sa"), Partitioned: true, Drop: "DROP INDEX " + r.quoted(r.table)},
		{Index: r.quoted(r.leaf), Table: r.quoted("pt150_sa_low"), Drop: "DROP INDEX CONCURRENTLY " + r.quoted(r.leaf)},
	}}, out.v.PartitionedIndexLockLost, "the verdict names, in the error's order, each index the attach left and its drop")
	assert.Nil(t, out.v.PartitionedIndexCancel)

	// Nothing was dropped without the lock: both are still there, and the
	// drops the verdict names remove them.
	assert.Equal(t, map[string]bool{r.table: false}, r.indexes(t, "pt150_sa"))
	assert.Equal(t, map[string]bool{r.leaf: false}, r.indexes(t, "pt150_sa_low"))
	for _, l := range out.v.PartitionedIndexLockLost.Remaining {
		_, err := pool.Exec(t.Context(), l.Drop)
		require.NoError(t, err)
	}
	assert.Empty(t, r.indexes(t, "pt150_sa"))
	assert.Empty(t, r.indexes(t, "pt150_sa_low"))
}

package executor_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scanStallDeadline bounds how long the test waits for a partition's index
// build to reach the scan gate and stop there.
const scanStallDeadline = 30 * time.Second

// scanGateKeyspace is the upper half of the advisory key the scan gate
// takes, so the gate's key does not collide with pg-sprite's table locks or
// with another package's test locks on the shared server.
const scanGateKeyspace = 0x7e57

// writerBlockingModes are the table lock modes that conflict with ROW
// EXCLUSIVE, the mode every INSERT, UPDATE, and DELETE takes on the table it
// writes. A session granted one of them on a partition holds every writer
// of that partition back for as long as it keeps it.
var writerBlockingModes = map[string]bool{
	"ShareLock":             true,
	"ShareRowExclusiveLock": true,
	"ExclusiveLock":         true,
	"AccessExclusiveLock":   true,
}

// partitionTableLock is one granted lock another session holds on a leaf
// partition of the tree.
type partitionTableLock struct {
	table string
	mode  string
	pid   int
}

// lockSample is what pg_locks showed on the tree's partitions at one point
// of the build.
type lockSample struct {
	point string
	locks []partitionTableLock
	err   error
}

// partitionTableLocks lists the granted locks every other session holds on
// the plain tables (relkind 'r') of the tree under parent, the observer's
// own session left out. The locks of indexes and of the partitioned parent
// are not listed.
func (f partitionedFixture) partitionTableLocks(ctx context.Context, parent string) ([]partitionTableLock, error) {
	rows, err := f.pool.Query(ctx, `
		SELECT c.relname, l.mode, l.pid
		  FROM pg_catalog.pg_locks l
		  JOIN pg_catalog.pg_partition_tree($1::regclass) tree ON tree.relid = l.relation
		  JOIN pg_catalog.pg_class c ON c.oid = l.relation
		 WHERE l.locktype = 'relation'
		   AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
		   AND l.granted
		   AND l.pid <> pg_backend_pid()
		   AND c.relkind = 'r'
		 ORDER BY c.relname, l.mode`, pgx.Identifier{f.schema, parent}.Sanitize())
	if err != nil {
		return nil, fmt.Errorf("read the locks on the partitions of %s: %w", parent, err)
	}
	defer rows.Close()
	var locks []partitionTableLock
	for rows.Next() {
		var l partitionTableLock
		if err := rows.Scan(&l.table, &l.mode, &l.pid); err != nil {
			return nil, err
		}
		locks = append(locks, l)
	}
	return locks, rows.Err()
}

// writerBlocking keeps the locks whose mode conflicts with ROW EXCLUSIVE.
func writerBlocking(locks []partitionTableLock) []partitionTableLock {
	var out []partitionTableLock
	for _, l := range locks {
		if writerBlockingModes[l.mode] {
			out = append(out, l)
		}
	}
	return out
}

// buildPoint names the step boundary of the build the clock is read at.
func buildPoint() string {
	switch {
	case inFlow("(*partitionedIndexFlow).attach"):
		return "before a partition's attach"
	case inFlow("buildIndexConcurrentlyOn"):
		return "in a partition's build session, before or after its statement"
	case inFlow("(*partitionedIndexFlow).createParentIndex"):
		return "before the parent's ON ONLY index"
	case inFlow("(*partitionedIndexFlow).processLeaf"):
		return "before a partition's concurrent build"
	default:
		return "the run's start or finish"
	}
}

// scanGate is an advisory lock the test holds while an index expression
// waits on it, which stops an index build in the middle of its table scan
// with every lock the build holds for that scan still granted.
type scanGate struct {
	f        partitionedFixture
	key      int64
	release  func()
	released bool
}

// holdScanGate creates scan_gate(int), an index expression that returns its
// argument after it has taken and let go of the gate's advisory lock in
// shared mode, and takes that lock exclusively on a session of its own, so
// every row an index build evaluates the expression on waits until release.
// release is idempotent and also runs when the test ends.
func (f partitionedFixture) holdScanGate(t *testing.T) *scanGate {
	t.Helper()
	g := &scanGate{f: f, key: scanGateKeyspace<<32 | int64(f.tableOID(t, "orders"))}
	f.exec(t, `CREATE FUNCTION %[1]s.scan_gate(total int) RETURNS int
	LANGUAGE plpgsql
	IMMUTABLE
AS $$
BEGIN
	PERFORM pg_catalog.pg_advisory_lock_shared(%[2]d);
	PERFORM pg_catalog.pg_advisory_unlock_shared(%[2]d);
	RETURN total;
END
$$`, f.schema, g.key)
	conn, err := f.pool.Acquire(t.Context())
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, g.key)
	require.NoError(t, err)
	g.release = func() {
		if g.released {
			return
		}
		g.released = true
		_, err := conn.Exec(context.WithoutCancel(t.Context()), `SELECT pg_advisory_unlock($1)`, g.key)
		assert.NoError(t, err)
		conn.Release()
	}
	t.Cleanup(g.release)
	return g
}

// awaitWaiter waits until a session waits on the gate: an index build has
// reached its table scan and stopped there.
func (g *scanGate) awaitWaiter(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		require.NoError(t, g.f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_locks
				 WHERE locktype = 'advisory'
				   AND NOT granted
				   AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
				   AND classid::bigint = $1
				   AND objid::bigint = $2
				   AND objsubid = 1)`,
			g.key>>32, g.key&0xffffffff).Scan(&waiting))
		return waiting
	}, scanStallDeadline, 20*time.Millisecond, "a partition's index build must stop at the scan gate")
}

// indexBuildProgress is one row of pg_stat_progress_create_index for a table
// of the tree.
type indexBuildProgress struct {
	table   string
	command string
	phase   string
}

func (f partitionedFixture) treeIndexBuilds(t *testing.T, parent string) []indexBuildProgress {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `
		SELECT c.relname, p.command, p.phase
		  FROM pg_catalog.pg_stat_progress_create_index p
		  JOIN pg_catalog.pg_partition_tree($1::regclass) tree ON tree.relid = p.relid
		  JOIN pg_catalog.pg_class c ON c.oid = p.relid
		 WHERE p.datid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())`,
		pgx.Identifier{f.schema, parent}.Sanitize())
	require.NoError(t, err)
	defer rows.Close()
	var out []indexBuildProgress
	for rows.Next() {
		var p indexBuildProgress
		require.NoError(t, rows.Scan(&p.table, &p.command, &p.phase))
		out = append(out, p)
	}
	require.NoError(t, rows.Err())
	return out
}

// No step of BuildPartitionedIndex holds a lock on a partition table that
// blocks the partition's writers. The build's writes reach a partition in
// three kinds of step: the parent's CREATE INDEX ... ON ONLY, which builds
// nothing; each partition's CREATE INDEX CONCURRENTLY, which scans it under
// SHARE UPDATE EXCLUSIVE; and each ALTER INDEX ... ATTACH PARTITION, which
// locks the partition SHARE UPDATE EXCLUSIVE and the partition's index
// ACCESS EXCLUSIVE. A plain CREATE INDEX on a partition, or a parent index
// created without ON ONLY, which the server builds into every partition
// under SHARE, would hold writers back for a whole scan instead.
//
// What is asserted: at every point observed, no other session is granted
// SHARE, SHARE ROW EXCLUSIVE, EXCLUSIVE, or ACCESS EXCLUSIVE, the modes that
// conflict with a writer's ROW EXCLUSIVE, on any leaf partition table
// (relkind 'r') of the tree. The points are every step boundary the
// progress clock is read at (before the parent's ON ONLY index, before each
// partition's concurrent build, in the build's session just before and just
// after its statement, and before each attach), and the moment a
// partition's concurrent build is stopped in its table scan, where
// pg_stat_progress_create_index shows it scanning and the scan's own lock,
// SHARE UPDATE EXCLUSIVE, is held.
//
// What is not asserted: locks on indexes, and locks on the partitioned
// parent. docs/invariants.md LK-2 bounds every strong lock rather than
// forbidding it, and its BuildPartitionedIndex paragraph names the one the
// build takes: the attach holds ACCESS EXCLUSIVE on the partition's index,
// which holds back new statements on that partition for the attach's brief
// transaction under lock_timeout and statement_timeout
// (TestAttachPartitionLocksThePartitionsIndex pins it). The parent's ON
// ONLY index takes SHARE on the partitioned parent for its brief
// transaction, a catalog change that scans nothing. Both are brief steps of
// their own transactions, so neither is held while a partition is scanned.
func TestBuildPartitionedIndexNeverHoldsAWriterBlockingLockOnAPartition(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		partitions := f.ordersByRegion(t)
		gate := f.holdScanGate(t)
		stmt := fmt.Sprintf(`CREATE INDEX idx_orders_gated ON %[1]s.orders (%[1]s.scan_gate(total))`, f.schema)

		// The hook runs on the build's goroutine, so it records what it saw
		// and the test judges it once the build has returned.
		var boundaries []lockSample
		hook := func() bool {
			locks, err := f.partitionTableLocks(t.Context(), "orders")
			boundaries = append(boundaries, lockSample{point: buildPoint(), locks: locks, err: err})
			return false
		}
		done := make(chan buildOutcome, 1)
		go func() {
			rep, err := f.runWithHook(t, "orders", stmt, hook)
			done <- buildOutcome{rep, err}
		}()

		gate.awaitWaiter(t)
		builds := f.treeIndexBuilds(t, "orders")
		stalled, err := f.partitionTableLocks(t.Context(), "orders")
		require.NoError(t, err)
		gate.release()

		var got buildOutcome
		select {
		case got = <-done:
		case <-time.After(buildBudget.Overall):
			t.Fatalf("the build did not end within %s of the scan gate opening", buildBudget.Overall)
		}

		require.Len(t, builds, 1, "one partition's build must be stopped in its scan")
		assert.Contains(t, partitions, builds[0].table, "the stopped build must be a partition's own")
		assert.Equal(t, "CREATE INDEX CONCURRENTLY", builds[0].command)
		assert.Equal(t, "building index: scanning table", builds[0].phase)
		assert.Empty(t, writerBlocking(stalled), "no session may hold a writer-blocking lock on a partition while its index is scanned")
		assert.Contains(t, modesOn(stalled, builds[0].table), "ShareUpdateExclusiveLock",
			"the scanning build holds SHARE UPDATE EXCLUSIVE on its partition")

		require.NoError(t, got.err)
		f.requireCovered(t, "orders", "idx_orders_gated", partitions...)

		seen := map[string]int{}
		for _, s := range boundaries {
			require.NoError(t, s.err, "read the partitions' locks %s", s.point)
			assert.Empty(t, writerBlocking(s.locks), "no session may hold a writer-blocking lock on a partition %s", s.point)
			seen[s.point]++
		}
		assert.Equal(t, 1, seen["before the parent's ON ONLY index"])
		assert.Equal(t, len(partitions), seen["before a partition's concurrent build"])
		assert.Equal(t, 2*len(partitions), seen["in a partition's build session, before or after its statement"])
		assert.Equal(t, len(partitions), seen["before a partition's attach"])
	})
}

// modesOn lists the modes the locks hold on table.
func modesOn(locks []partitionTableLock, table string) []string {
	var modes []string
	for _, l := range locks {
		if l.table == table {
			modes = append(modes, l.mode)
		}
	}
	return modes
}

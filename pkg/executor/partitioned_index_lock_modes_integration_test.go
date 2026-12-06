package executor_test

import (
	"context"
	"fmt"
	"strings"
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

// treeLock is one granted lock another session holds on a relation of the
// tree: a leaf partition table or an index of one of the tree's tables.
type treeLock struct {
	table string
	mode  string
	pid   int
}

// Relation kinds treeLocks reads the locks of.
var (
	partitionTables = []string{"r"}
	treeIndexes     = []string{"i", "I"}
)

// lockSample is what pg_locks showed on the tree's partitions at one point
// of the build.
type lockSample struct {
	point string
	locks []treeLock
	err   error
}

// treeLocks lists the granted locks every other session holds on the
// relations of the given kinds in the tree under parent, the observer's own
// session left out: its tables, and the indexes on those tables.
// partitionTables reads the leaf partition tables (relkind 'r'), not the
// partitioned parent; treeIndexes reads every index of the tree, the
// partitioned parent's included.
func (f partitionedFixture) treeLocks(ctx context.Context, parent string, relkinds []string) ([]treeLock, error) {
	rows, err := f.pool.Query(ctx, `
		WITH tree AS (
			SELECT relid FROM pg_catalog.pg_partition_tree($1::regclass)
		), relations AS (
			SELECT relid AS oid FROM tree
			UNION
			SELECT i.indexrelid FROM pg_catalog.pg_index i JOIN tree ON tree.relid = i.indrelid
		)
		SELECT c.relname, l.mode, l.pid
		  FROM pg_catalog.pg_locks l
		  JOIN relations r ON r.oid = l.relation
		  JOIN pg_catalog.pg_class c ON c.oid = l.relation
		 WHERE l.locktype = 'relation'
		   AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
		   AND l.granted
		   AND l.pid <> pg_backend_pid()
		   AND c.relkind::text = ANY($2)
		 ORDER BY c.relname, l.mode`, pgx.Identifier{f.schema, parent}.Sanitize(), relkinds)
	if err != nil {
		return nil, fmt.Errorf("read the locks on the relations of %s: %w", parent, err)
	}
	defer rows.Close()
	var locks []treeLock
	for rows.Next() {
		var l treeLock
		if err := rows.Scan(&l.table, &l.mode, &l.pid); err != nil {
			return nil, err
		}
		locks = append(locks, l)
	}
	return locks, rows.Err()
}

// writerBlocking keeps the locks whose mode conflicts with ROW EXCLUSIVE.
func writerBlocking(locks []treeLock) []treeLock {
	var out []treeLock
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
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting bool
		err := g.f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_locks
				 WHERE locktype = 'advisory'
				   AND NOT granted
				   AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
				   AND classid::bigint = $1
				   AND objid::bigint = $2
				   AND objsubid = 1)`,
			g.key>>32, g.key&0xffffffff).Scan(&waiting)
		if !assert.NoError(c, err, "read the gate's waiters") {
			return
		}
		assert.True(c, waiting)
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

// While a partition is scanned, BuildPartitionedIndex holds no lock that
// blocks a partition's writers, on a partition table or on an index of the
// tree, and it holds none on a partition table at the step boundaries it
// reads the progress clock at. The build's writes reach a partition in three
// kinds of step: the parent's CREATE INDEX ... ON ONLY, which builds
// nothing; each partition's CREATE INDEX CONCURRENTLY, which scans it under
// SHARE UPDATE EXCLUSIVE; and each ALTER INDEX ... ATTACH PARTITION, which
// locks the partition SHARE UPDATE EXCLUSIVE and the partition's index
// ACCESS EXCLUSIVE. A plain CREATE INDEX on a partition, or a parent index
// created without ON ONLY, which the server builds into every partition
// under SHARE, would hold writers back for a whole scan instead.
//
// What is asserted: no other session is granted SHARE, SHARE ROW EXCLUSIVE,
// EXCLUSIVE, or ACCESS EXCLUSIVE, the modes that conflict with a writer's
// ROW EXCLUSIVE, on any leaf partition table (relkind 'r') of the tree at
// every step boundary the progress clock is read at (before the parent's ON
// ONLY index, before each partition's concurrent build, in the build's
// session just before and just after its statement, and before each
// attach). At the moment a partition's concurrent build is stopped in its
// table scan, where pg_stat_progress_create_index shows it scanning and the
// scan's own lock, SHARE UPDATE EXCLUSIVE, is held, no other session holds
// one of those modes on a partition table or on any index of the tree, and
// an INSERT into the partition being scanned and one into another partition
// each finish within a short lock_timeout.
//
// What is not asserted: locks taken and released inside the brief attach and
// ON ONLY transactions, which no sample lands in, since the clock is read
// before each of them begins and next after it commits; locks on the
// partitioned parent; and index locks outside the scan. docs/invariants.md
// LK-2 bounds every strong lock rather than forbidding it, and its
// BuildPartitionedIndex paragraph names the one the build takes: the attach
// holds ACCESS EXCLUSIVE on the partition's index, which holds back new
// statements on that partition for the attach's brief transaction under
// lock_timeout and statement_timeout
// (TestAttachPartitionLocksThePartitionsIndex pins it). The parent's ON ONLY
// index takes SHARE on the partitioned parent for its brief transaction, a
// catalog change that scans nothing. Both are brief steps of their own
// transactions, so neither is held while a partition is scanned.
func TestBuildPartitionedIndexHoldsNoWriterBlockingLockWhileAPartitionIsScanned(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		partitions := f.ordersByRegion(t)
		gate := f.holdScanGate(t)
		stmt := fmt.Sprintf(`CREATE INDEX idx_orders_gated ON %[1]s.orders (%[1]s.scan_gate(total))`, f.schema)

		// The hook runs on the build's goroutine, so it records what it saw
		// and the test judges it once the build has returned.
		var boundaries []lockSample
		hook := func() bool {
			locks, err := f.treeLocks(t.Context(), "orders", partitionTables)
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
		stalled, err := f.treeLocks(t.Context(), "orders", partitionTables)
		require.NoError(t, err)
		stalledIndexes, err := f.treeLocks(t.Context(), "orders", treeIndexes)
		require.NoError(t, err)
		// One INSERT routed to the partition being scanned and one to another
		// partition, each rolled back. Neither partition has a ready index
		// yet, so neither evaluates the gated expression.
		writes := map[string]error{}
		if len(builds) == 1 {
			scanned := builds[0].table
			writes[scanned] = f.insertWithin(t, scanned, writerProbeLockTimeout)
			other := otherThan(partitions, scanned)
			writes[other] = f.insertWithin(t, other, writerProbeLockTimeout)
		}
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
		assert.Empty(t, writerBlocking(stalledIndexes), "no session may hold a writer-blocking lock on an index of the tree while a partition is scanned")
		assert.Len(t, writes, 2, "an INSERT into the scanned partition and one into another")
		for table, err := range writes {
			assert.NoError(t, err, "an INSERT into %s must not wait on the build", table)
		}

		require.NoError(t, got.err)
		f.requireCovered(t, "orders", "idx_orders_gated", partitions...)

		seen := map[string]int{}
		for _, s := range boundaries {
			require.NoError(t, s.err, "read the partitions' locks %s", s.point)
			assert.Empty(t, writerBlocking(s.locks), "no session may hold a writer-blocking lock on a partition %s", s.point)
			seen[s.point]++
		}
		// The lock sampling must see every step boundary: when the build
		// reads the progress clock at more or fewer points, update buildPoint
		// and these counts together.
		assert.Equal(t, 1, seen["before the parent's ON ONLY index"], samplingCoverage)
		assert.Equal(t, len(partitions), seen["before a partition's concurrent build"], samplingCoverage)
		assert.Equal(t, 2*len(partitions), seen["in a partition's build session, before or after its statement"], samplingCoverage)
		assert.Equal(t, len(partitions), seen["before a partition's attach"], samplingCoverage)
	})
}

// samplingCoverage explains a failed count of lock samples at a step
// boundary.
const samplingCoverage = "the lock sampling must see every step boundary; update buildPoint if the progress clock reads moved"

// writerProbeLockTimeout is the lock_timeout an INSERT into a partition runs
// under while a partition's index build is stopped in its scan.
const writerProbeLockTimeout = 500 * time.Millisecond

// insertWithin inserts one row through orders that the parent routes to the
// partition table, orders_<region>, under lockTimeout, and rolls it back,
// returning the INSERT's error.
func (f partitionedFixture) insertWithin(t *testing.T, table string, lockTimeout time.Duration) error {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context())))
	}()
	_, err = tx.Exec(t.Context(), fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, lockTimeout.Milliseconds()))
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `
		INSERT INTO `+pgx.Identifier{f.schema, "orders"}.Sanitize()+` (id, region, total, note)
		VALUES (1000, $1, 1, 'probe')`,
		strings.TrimPrefix(table, "orders_"))
	return err
}

// otherThan returns the first of tables that is not table.
func otherThan(tables []string, table string) string {
	for _, other := range tables {
		if other != table {
			return other
		}
	}
	return ""
}

// modesOn lists the modes the locks hold on table.
func modesOn(locks []treeLock, table string) []string {
	var modes []string
	for _, l := range locks {
		if l.table == table {
			modes = append(modes, l.mode)
		}
	}
	return modes
}

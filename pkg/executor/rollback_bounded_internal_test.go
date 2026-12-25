package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// stoppedTransaction is one executor transaction stopped between two of its
// statements while the network stops delivering.
type stoppedTransaction struct {
	// url is the server; direct is a pool on it that bypasses the proxy.
	url    string
	direct *pgxpool.Pool
	// stallAfter is the start of the statement after which the caller
	// stops and the network stalls.
	stallAfter string
	// locked, when set, is the table the transaction holds ACCESS
	// EXCLUSIVE on when it is stopped.
	locked string
	// run calls the function under test on the stalling pool.
	run func(ctx context.Context, pool *pgxpool.Pool) error
}

// requireRollbackGivesWay runs s on a one-connection pool behind a stalling
// proxy. Right after s.stallAfter finishes, the network stops delivering and
// the caller's context is cancelled, so the transaction's next statement
// fails at once and its deferred rollback is sent on a live session whose
// reply never comes. The function returns within sessionCleanupTimeout of
// the stop, and the pool never hands that connection out again. An
// unbounded rollback waits until the network recovers.
func requireRollbackGivesWay(t *testing.T, s stoppedTransaction) {
	t.Helper()
	cfg, proxy := stallingPoolConfig(t, s.url)
	cfg.MaxConns = 1
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var (
		stalledPID   uint32
		lockedAtStop bool
	)
	stopped := make(chan time.Time, 1)
	cfg.ConnConfig.Tracer = &stopAfterTracer{after: s.stallAfter, onEnd: func(conn *pgx.Conn) {
		stalledPID = conn.PgConn().PID()
		if s.locked != "" {
			lockedAtStop = holdsAccessExclusive(t, s.direct, stalledPID, s.locked)
		}
		at := time.Now()
		proxy.stall()
		stop()
		stopped <- at
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	done := make(chan error, 1)
	var running sync.WaitGroup
	running.Go(func() { done <- s.run(ctx, pool) })
	// The bound runs from the stop, so the work before it, slow on a loaded
	// machine, is waited out first.
	var stoppedAt time.Time
	select {
	case stoppedAt = <-stopped:
	case err := <-done:
		require.FailNow(t, "the transaction ended before it reached its stop", "after %q: %v", s.stallAfter, err)
	case <-time.After(time.Minute):
		// The worker may be stalled short of the stop, so it is stopped and
		// the network delivers again before it is waited for.
		stop()
		proxy.resume()
		running.Wait()
		require.FailNow(t, "the transaction never reached its stop", "after %q", s.stallAfter)
	}
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(sessionCleanupTimeout + 5*time.Second):
		// Only the network's recovery ends an unbounded rollback.
		proxy.resume()
		running.Wait()
		require.FailNow(t, "the stopped transaction's rollback did not give way within its bound")
	}
	elapsed := time.Since(stoppedAt)
	t.Logf("the function returned %s after the stop", elapsed)
	proxy.resume()

	if s.locked != "" {
		require.True(t, lockedAtStop, "the stop landed while the transaction held ACCESS EXCLUSIVE on %s", s.locked)
	}
	require.ErrorIs(t, runErr, context.Canceled, "the caller's stop ended the transaction")
	assert.GreaterOrEqual(t, elapsed, sessionCleanupTimeout-100*time.Millisecond, "the rollback waited on the stalled network until its cap")
	assert.Less(t, elapsed, sessionCleanupTimeout+time.Second, "the rollback gives way at sessionCleanupTimeout")

	next, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(next.Release)
	assert.NotEqual(t, stalledPID, next.Conn().PgConn().PID(), "the pool does not hand the stalled connection out again")
	assert.Equal(t, byte('I'), next.Conn().PgConn().TxStatus())
}

// lockReadTimeout bounds holdsAccessExclusive's read, which runs inside the
// transaction's stop and so must end for the harness to report a failure.
const lockReadTimeout = 10 * time.Second

// holdsAccessExclusive reports whether the backend pid holds ACCESS
// EXCLUSIVE on the table named table.
func holdsAccessExclusive(t *testing.T, direct *pgxpool.Pool, pid uint32, table string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), lockReadTimeout)
	defer cancel()
	var n int
	require.NoError(t, direct.QueryRow(ctx, `
		SELECT count(*) FROM pg_locks
		 WHERE pid = $1
		   AND mode = 'AccessExclusiveLock'
		   AND relation = $2::regclass`, int32(pid), table).Scan(&n))
	return n > 0
}

// startWithSchema starts a server, creates a schema on it, runs setup there
// with %[1]s standing for the schema, and returns the server's URL, a pool
// on it, and the schema.
func startWithSchema(t *testing.T, setup string) (string, *pgxpool.Pool, string) {
	t.Helper()
	url := testutil.StartPostgres(t)
	direct, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(direct.Close)
	schema := testutil.NewSchema(t, direct)
	_, err = direct.Exec(t.Context(), fmt.Sprintf(setup, schema))
	require.NoError(t, err)
	return url, direct, schema
}

// indexDefinition reads the definition of schema.index as a plan carries it.
func indexDefinition(t *testing.T, direct *pgxpool.Pool, schema, index string) string {
	t.Helper()
	var def string
	require.NoError(t, direct.QueryRow(t.Context(),
		"SELECT pg_get_indexdef(format('%I.%I', $1::text, $2::text)::regclass)", schema, index).Scan(&def))
	return def
}

var stoppedBlockingBudget = BlockingBudget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}

var stoppedBudget = Budget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}

// An accepted blocking DROP INDEX stopped once it holds the table's ACCESS
// EXCLUSIVE lock, before its replica identity check, gives way at the
// rollback's cap.
func TestAcceptedBlockingStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY,
		    c  int
		);
		CREATE INDEX t_c ON %[1]s.t (c)`)
	table := pgx.Identifier{schema, "t"}
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "LOCK TABLE", locked: table.Sanitize(),
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := ExecuteAcceptedBlocking(ctx, pool, "DROP INDEX "+pgx.Identifier{schema, "t_c"}.Sanitize(), table, stoppedBlockingBudget)
			return err
		},
	})
}

// A blocking drop of a partitioned index stopped once it holds the tree's
// ACCESS EXCLUSIVE lock, before it reads the index, gives way at the
// rollback's cap.
func TestBlockingPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.events (
		    id int,
		    c  int
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE INDEX events_c_idx ON %[1]s.events (c)`)
	definition := indexDefinition(t, direct, schema, "events_c_idx")
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "LOCK TABLE", locked: pgx.Identifier{schema, "events"}.Sanitize(),
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := ExecuteBlockingPartitionedIndexDrop(ctx, pool, schema, "events", "events_c_idx", definition, stoppedBlockingBudget)
			return err
		},
	})
}

// The drop of an unfinished partitioned index build stopped once it holds
// the tree's ACCESS EXCLUSIVE lock gives way at the rollback's cap. The
// index is built ON ONLY the parent, so it stays invalid: the leftover an
// unfinished build leaves. The test drives the drop's transaction directly;
// DropUnfinishedPartitionedIndex only wraps it in the parent's advisory
// lock, on a dedicated session outside the pool.
func TestUnfinishedPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.events (
		    id int,
		    c  int
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE INDEX events_c_idx ON ONLY %[1]s.events (c)`)
	definition := indexDefinition(t, direct, schema, "events_c_idx")
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "LOCK TABLE", locked: pgx.Identifier{schema, "events"}.Sanitize(),
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := dropUnfinishedPartitionedIndex(ctx, pool, schema, "events", "events_c_idx", definition, stoppedBlockingBudget, progress.WallClock{})
			return err
		},
	})
}

// A table drop stopped once it holds the table's ACCESS EXCLUSIVE lock,
// before it rereads the table, gives way at the rollback's cap.
func TestDropTableStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	m, err := schemadiff.Introspect(t.Context(), direct, schema, "t")
	require.NoError(t, err)
	definition := schemadiff.DroppedTableDefinition(m)
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "LOCK TABLE ONLY", locked: pgx.Identifier{schema, "t"}.Sanitize(),
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			return ExecuteDropTable(ctx, pool, schema, "t", definition, stoppedBudget, DefaultRetryPolicy())
		},
	})
}

// A statistics refresh stopped once its budgets are set, before it reads
// the tables it covers, gives way at the rollback's cap.
func TestRefreshTableStatisticsStoppedRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	pt, err := preflight.CheckTable(t.Context(), direct, schema, "t", preflight.NoSizeLimit)
	require.NoError(t, err)
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "SET LOCAL lock_timeout",
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := RefreshTableStatistics(ctx, pool, pt, stoppedBudget)
			return err
		},
	})
}

// The optimistic and create paths' attempt stopped once its budgets are
// set, before its standby check, gives way at the rollback's cap.
func TestOptimisticAttemptStoppedRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	st, err := statement.ParseOne("ALTER TABLE " + pgx.Identifier{schema, "t"}.Sanitize() + " ADD COLUMN c int")
	require.NoError(t, err)
	requireRollbackGivesWay(t, stoppedTransaction{
		url: url, direct: direct, stallAfter: "SET LOCAL lock_timeout",
		run: func(ctx context.Context, pool *pgxpool.Pool) error {
			return executeBoundedAttemptAs(ctx, pool, st, stoppedBudget, AttemptSearchPath(schema, nil), "", nil, nil)
		},
	})
}

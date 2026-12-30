package testutil

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// StoppedTransaction is one transaction stopped between two of its
// statements while the network stops delivering.
type StoppedTransaction struct {
	// URL is the server; Direct is a pool on it that bypasses the proxy.
	URL    string
	Direct *pgxpool.Pool
	// StallAfter is the start of the statement after which the caller
	// stops and the network stalls.
	StallAfter string
	// Locked, when set, is the table the transaction holds ACCESS
	// EXCLUSIVE on when it is stopped.
	Locked string
	// Cap is the bound on the transaction's rollback after the stop.
	Cap time.Duration
	// Run calls the function under test on the stalling pool.
	Run func(ctx context.Context, pool *pgxpool.Pool) error
}

// RequireRollbackGivesWay runs s on a one-connection pool behind a stalling
// proxy. Right after s.StallAfter finishes, the network stops delivering
// and the caller's context is cancelled, so the transaction's next
// statement fails at once and its deferred rollback is sent on a live
// session whose reply never comes. The function returns within s.Cap of
// the stop, and the pool never hands that connection out again. An
// unbounded rollback waits until the network recovers.
func RequireRollbackGivesWay(t *testing.T, s StoppedTransaction) {
	t.Helper()
	cfg, proxy := StallingPoolConfig(t, s.URL)
	cfg.MaxConns = 1
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var (
		stalledPID   uint32
		lockedAtStop bool
	)
	stopped := make(chan time.Time, 1)
	cfg.ConnConfig.Tracer = &StopAfterTracer{After: s.StallAfter, OnEnd: func(conn *pgx.Conn) {
		stalledPID = conn.PgConn().PID()
		if s.Locked != "" {
			lockedAtStop = holdsAccessExclusive(t, s.Direct, stalledPID, s.Locked)
		}
		at := time.Now()
		proxy.Stall()
		stop()
		stopped <- at
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	done := make(chan error, 1)
	var running sync.WaitGroup
	running.Go(func() { done <- s.Run(ctx, pool) })
	// The bound runs from the stop, so the work before it, slow on a loaded
	// machine, is waited out first.
	var stoppedAt time.Time
	select {
	case stoppedAt = <-stopped:
	case err := <-done:
		require.FailNow(t, "the transaction ended before it reached its stop", "after %q: %v", s.StallAfter, err)
	case <-time.After(time.Minute):
		// The worker may be stalled short of the stop, so it is stopped and
		// the network delivers again before it is waited for.
		stop()
		proxy.Resume()
		running.Wait()
		require.FailNow(t, "the transaction never reached its stop", "after %q", s.StallAfter)
	}
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(s.Cap + 5*time.Second):
		// Only the network's recovery ends an unbounded rollback.
		proxy.Resume()
		running.Wait()
		require.FailNow(t, "the stopped transaction's rollback did not give way within its bound")
	}
	elapsed := time.Since(stoppedAt)
	t.Logf("the function returned %s after the stop", elapsed)
	proxy.Resume()

	if s.Locked != "" {
		require.True(t, lockedAtStop, "the stop landed while the transaction held ACCESS EXCLUSIVE on %s", s.Locked)
	}
	require.ErrorIs(t, runErr, context.Canceled, "the caller's stop ended the transaction")
	assert.GreaterOrEqual(t, elapsed, s.Cap-100*time.Millisecond, "the rollback waited on the stalled network until its cap")
	assert.Less(t, elapsed, s.Cap+time.Second, "the rollback gives way at its cap")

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

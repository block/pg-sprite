package dbconn_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// A caller stopped between two statements of a transaction rolls it back
// on a live session. Here the network stops delivering just as the
// ROLLBACK is sent, so its reply never comes. The rollback gives way within
// RollbackTimeout, and the connection it leaves in an unknown transaction
// state is closed, so the pool destroys it on release and the next acquire
// gets a different backend.
func TestRollbackBoundedGivesWayWhenTheRoundTripStalls(t *testing.T) {
	cfg, proxy := testutil.StallingPoolConfig(t, testutil.StartPostgres(t))
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	// pool.Close waits for every acquired connection, so a failed assertion
	// below must still release this one. A second Release is a no-op.
	t.Cleanup(conn.Release)
	stalledPID := conn.Conn().PgConn().PID()
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT 1")
	require.NoError(t, err)

	stopped, stop := context.WithCancel(t.Context())
	stop()
	proxy.Stall()
	done := make(chan error, 1)
	start := time.Now()
	var rollback sync.WaitGroup
	rollback.Go(func() { done <- dbconn.RollbackBounded(stopped, tx) })
	var rollbackErr error
	select {
	case rollbackErr = <-done:
	case <-time.After(dbconn.RollbackTimeout + 5*time.Second):
		// Closing the socket ends a rollback that never gives way.
		_ = conn.Conn().PgConn().Conn().Close() // the failure below is the one reported
		rollback.Wait()
		conn.Release()
		require.FailNow(t, "the rollback did not give way within its bound")
	}
	elapsed := time.Since(start)
	t.Logf("the rollback returned after %s", elapsed)
	proxy.Resume()

	require.Error(t, rollbackErr, "the stalled rollback did not complete")
	assert.ErrorIs(t, rollbackErr, context.DeadlineExceeded, "the cap, not the stop, ended it: the stop never reaches a detached rollback")
	assert.GreaterOrEqual(t, elapsed, dbconn.RollbackTimeout-100*time.Millisecond)
	assert.Less(t, elapsed, dbconn.RollbackTimeout+time.Second, "the rollback gives way at RollbackTimeout")
	assert.True(t, conn.Conn().IsClosed(), "a connection in an unknown transaction state is closed")
	conn.Release()

	next, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(next.Release)
	assert.NotEqual(t, stalledPID, next.Conn().PgConn().PID(), "the pool does not hand the closed connection out again")
	assert.Equal(t, byte('I'), next.Conn().PgConn().TxStatus())
}

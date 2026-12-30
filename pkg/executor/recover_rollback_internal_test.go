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
)

// The abandonment proof holds SHARE UPDATE EXCLUSIVE on the table when the
// caller stops it and the network stops delivering. quarantineAbandonedIndex
// still returns within sessionCleanupTimeout, because its deferred rollback
// is bounded, and closes the connection. The server, which never hears from
// the client, ends the session once it has sat idle in the transaction past
// the proof's idle bound, which releases the lock while the network is still
// down; without that bound the lock stays until the network recovers.
func TestQuarantineStoppedMidProofGivesWayAndTheServerFreesItsLock(t *testing.T) {
	url := testutil.StartPostgres(t)
	direct, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(direct.Close)
	schema := testutil.NewSchema(t, direct)
	_, err = direct.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY,
		    c  int
		);
		INSERT INTO %[1]s.t VALUES (1, 7), (2, 7)`, schema))
	require.NoError(t, err)
	// The duplicate values fail the unique build and leave its invalid
	// index behind, the entry the recovery quarantines.
	buildSQL := fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY idx_left ON %s.t (c)", schema)
	_, err = direct.Exec(t.Context(), buildSQL)
	require.Error(t, err)

	heldBy := func(pid uint32) bool {
		var n int
		require.NoError(t, direct.QueryRow(context.WithoutCancel(t.Context()), `
			SELECT count(*) FROM pg_locks
			 WHERE pid = $1
			   AND mode = 'ShareUpdateExclusiveLock'
			   AND relation = format('%I.t', $2::text)::regclass`, int32(pid), schema).Scan(&n))
		return n > 0
	}

	cfg, proxy := testutil.StallingPoolConfig(t, url)
	cfg.MaxConns = 2
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var pid uint32
	heldAtStop := false
	cfg.ConnConfig.Tracer = &testutil.StopAfterTracer{After: "LOCK TABLE", OnEnd: func(*pgx.Conn) {
		heldAtStop = heldBy(pid)
		proxy.Stall()
		stop()
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	pid = conn.Conn().PgConn().PID()

	build, err := admitConcurrentIndexBuild(buildSQL)
	require.NoError(t, err)
	target, err := resolveTarget(t.Context(), conn, build)
	require.NoError(t, err)
	existing, found, err := inspectInvalidIndex(t.Context(), conn, target.schema, build.index)
	require.NoError(t, err)
	require.True(t, found)

	start := time.Now()
	done := make(chan error, 1)
	var quarantine sync.WaitGroup
	quarantine.Go(func() { done <- quarantineAbandonedIndex(ctx, conn, target, build.index, existing) })
	select {
	case err = <-done:
	case <-time.After(sessionCleanupTimeout + 5*time.Second):
		proxy.Resume()
		quarantine.Wait()
		require.FailNow(t, "quarantineAbandonedIndex did not return within its bound")
	}
	elapsed := time.Since(start)
	require.True(t, heldAtStop, "the stop landed while the proof held its lock")
	require.Error(t, err, "the stopped proof renamed nothing")
	assert.Less(t, elapsed, sessionCleanupTimeout+time.Second, "the deferred rollback gives way at sessionCleanupTimeout")
	assert.True(t, conn.Conn().IsClosed(), "a connection whose rollback did not finish is closed")

	// The network is still down: only the server's own idle bound can end
	// the session now.
	serverFreesTheLock := sessionCleanupTimeout + 5*time.Second
	assert.Eventually(t, func() bool { return !heldBy(pid) }, serverFreesTheLock, 100*time.Millisecond,
		"the server released the proof's lock while the client could not reach it")
	proxy.Resume()
}

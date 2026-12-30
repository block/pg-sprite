package executor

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

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// busyBackendDeadline bounds the wait for a busy backend to show its
// statement as active.
const busyBackendDeadline = 5 * time.Second

// settlePool is a pool on a database of the test's own, so the backends the
// tests read in pg_stat_activity are only theirs.
func settlePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// startBusyBackend runs query on a session of its own until the test ends,
// and returns that session's backend pid once the statement is active.
func startBusyBackend(t *testing.T, pool *pgxpool.Pool, query string) uint32 {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), pool.Config().ConnString())
	require.NoError(t, err)
	pid := conn.PgConn().PID()
	var running sync.WaitGroup
	running.Go(func() {
		// The statement ends when the test cancels it or closes the
		// session; its error is that ending.
		_, _ = conn.Exec(context.WithoutCancel(t.Context()), query)
	})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, err := pool.Exec(ctx, `SELECT pg_cancel_backend($1)`, int64(pid))
		assert.NoError(t, err)
		running.Wait()
		assert.NoError(t, conn.Close(ctx))
	})
	require.Eventually(t, func() bool { return activeStatements(t, pool, pid, query) == 1 },
		busyBackendDeadline, 20*time.Millisecond, "the busy backend must start its statement")
	return pid
}

// activeStatements counts the backends with pid that are running query.
func activeStatements(t *testing.T, pool *pgxpool.Pool, pid uint32, query string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		  FROM pg_stat_activity
		 WHERE pid = $1
		   AND state = 'active'
		   AND query = $2`, int64(pid), query).Scan(&n))
	return n
}

// The drop's backend still runs the statement the client gave up on, so the
// stop cancels it and returns only once the backend no longer runs it.
func TestStopInterruptedDropCancelsTheDropsBackendAndWaitsForIt(t *testing.T) {
	pool := settlePool(t)
	const statement = `SELECT pg_sleep(30)`
	pid := startBusyBackend(t, pool, statement)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	ctx, cancel := context.WithTimeout(t.Context(), sessionCleanupTimeout)
	defer cancel()

	err = stopInterruptedDrop(ctx, conn, pid, statement)

	require.NoError(t, err)
	assert.Zero(t, activeStatements(t, pool, pid, statement), "the backend no longer runs the statement once the stop returns")
}

// The pid now runs a statement other than the drop, as a pid the server
// gave to another session would, so the stop cancels nothing: it waits for a
// backend that never stops until its context ends, and the other statement
// still runs.
func TestStopInterruptedDropLeavesABackendThatRunsAnotherStatement(t *testing.T) {
	pool := settlePool(t)
	const other = `SELECT pg_sleep(30)`
	pid := startBusyBackend(t, pool, other)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	err = stopInterruptedDrop(ctx, conn, pid, `DROP INDEX CONCURRENTLY "s"."i"`)

	require.Error(t, err, "the wait ends with its context, since the backend never stops")
	assert.Equal(t, 1, activeStatements(t, pool, pid, other), "a backend running another statement is not cancelled")
}

// renamedLeftover creates an index on a table in a schema of its own and
// renames it to its quarantine name, as the recovery does before it drops
// it, and returns its OID, its built name, and its name now.
func renamedLeftover(t *testing.T, pool *pgxpool.Pool) (oid uint32, built, renamed string) {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.pt (
			a int
		);
		CREATE INDEX idx_orig ON %[1]s.pt (a)`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	built = pgx.Identifier{schema, "idx_orig"}.Sanitize()
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, built).Scan(&oid))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER INDEX %s RENAME TO %s`, built, quarantineName(oid)))
	require.NoError(t, err)
	return oid, built, pgx.Identifier{schema, quarantineName(oid)}.Sanitize()
}

// The recovery renamed the failed build's invalid index and its drop was cut
// short; the recovery already stopped the drop and named the index. The
// leftover is named as the recovery named it, and the message says the
// name the fault printed is gone.
func TestSettleFailedLeftoverNamesTheIndexAnInterruptedRecoveryRenamed(t *testing.T) {
	pool := settlePool(t)
	oid, built, renamed := renamedLeftover(t, pool)
	f := &partitionedIndexFlow{pool: pool}

	got, err := f.settleFailedLeftover(t.Context(), oid, built, &concurrentDropInterruptedError{Index: renamed, err: context.Canceled})

	assert.Equal(t, renamed, got)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "remove it with DROP INDEX CONCURRENTLY "+renamed)
	assert.Contains(t, err.Error(), built+" no longer exists")
}

// The recovery renamed the index and then failed some other way, so the
// index is read back by OID and named as it is now, with the statement that
// removes it, and the message says the name the fault printed is gone.
func TestSettleFailedLeftoverReadsBackTheIndexARecoveryRenamed(t *testing.T) {
	pool := settlePool(t)
	oid, built, renamed := renamedLeftover(t, pool)
	f := &partitionedIndexFlow{pool: pool}
	failed := errors.New("the recovery failed")

	got, err := f.settleFailedLeftover(t.Context(), oid, built, failed)

	assert.Equal(t, renamed, got)
	require.ErrorIs(t, err, failed)
	assert.Contains(t, err.Error(), "remove it with DROP INDEX CONCURRENTLY "+renamed)
	assert.Contains(t, err.Error(), built+" no longer exists")
}

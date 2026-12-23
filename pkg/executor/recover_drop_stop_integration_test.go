package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// idleBackend opens a session that runs nothing until the test ends and
// returns its backend pid: a drop's backend that has already stopped.
func idleBackend(t *testing.T, pool *pgxpool.Pool) uint32 {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), pool.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	return conn.PgConn().PID()
}

// The drop's backend never stops: the pid runs another statement, so the
// stop cancels nothing and waits for a stop that never comes. The recovery
// still returns within one sessionCleanupTimeout of the stop, records why
// the stop is unproven, and says the index was not shown removed rather
// than that it stays.
func TestSettleInterruptedDropBoundsItsStopWhenTheBackendNeverStops(t *testing.T) {
	pool := settlePool(t)
	pid := startBusyBackend(t, pool, `SELECT pg_sleep(60)`)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()

	start := time.Now()
	dropped, err := settleInterruptedDrop(t.Context(), conn, indexTarget{schema: "s"}, invalidIndex{oid: 424242}, pid, context.Canceled, 0)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Zero(t, dropped)
	interrupted, ok := errors.AsType[*concurrentDropInterruptedError](err)
	require.True(t, ok)
	require.Error(t, interrupted.Stop, "the stop is unproven")
	assert.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), `"s"."pgsprite_abandoned_424242" was not shown removed`)
	assert.NotContains(t, err.Error(), "stays as", "an unproven stop does not claim the index stays")
	assert.Less(t, elapsed, sessionCleanupTimeout+time.Second, "the stop is bounded by sessionCleanupTimeout")
}

// The drop committed before the caller's cancel reached the server: its
// backend has stopped and the entry is gone. The drop is reported, and the
// caller's cancellation is still returned with its own code, so the
// recovery does not go on to its next step on the ended context, where an
// untyped context error would read as an execution failure.
func TestSettleInterruptedDropKeepsTheCancellationOfADropThatFinished(t *testing.T) {
	pool := settlePool(t)
	pid := idleBackend(t, pool)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	const gone = 999999999

	stopped := fmt.Errorf("drop quarantined index: %w", ErrCancelledByCaller)
	dropped, err := settleInterruptedDrop(t.Context(), conn, indexTarget{schema: "s"}, invalidIndex{oid: gone}, pid, stopped, time.Second)

	assert.Equal(t, DroppedIndex{Schema: "s", Index: quarantineName(gone), IndexOID: gone, Duration: time.Second}, dropped)
	require.ErrorIs(t, err, ErrCancelledByCaller)
	assert.Equal(t, CodeCancelledByCaller, OutcomeCode(err))
	assert.NotErrorAs(t, err, new(*concurrentDropInterruptedError), "nothing is left to remove")
}

// The drop was stopped and the index stays, but under another name than
// the quarantine name the drop ran against, as when an operator renamed it
// once the cancelled drop let go of its locks. The error names the index as
// the catalog names it now, with the statement that removes it.
func TestSettleInterruptedDropNamesTheIndexAsTheCatalogDoesNow(t *testing.T) {
	pool := settlePool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
		    c int
		);
		CREATE INDEX t_c_renamed ON %[1]s.t (c);`, schema))
	require.NoError(t, err)
	var oid uint32
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT oid FROM pg_class WHERE relname = 't_c_renamed' AND relnamespace = $1::regnamespace`, schema).Scan(&oid))
	pid := idleBackend(t, pool)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()

	dropped, err := settleInterruptedDrop(t.Context(), conn, indexTarget{schema: schema}, invalidIndex{oid: oid}, pid, context.Canceled, 0)

	assert.Zero(t, dropped)
	interrupted, ok := errors.AsType[*concurrentDropInterruptedError](err)
	require.True(t, ok)
	current := pgx.Identifier{schema, "t_c_renamed"}.Sanitize()
	assert.Equal(t, current, interrupted.Index)
	assert.NoError(t, interrupted.Stop)
	assert.Contains(t, err.Error(), "remove it with DROP INDEX CONCURRENTLY "+current)
}

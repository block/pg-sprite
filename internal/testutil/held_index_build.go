package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldIndexBuildDeadline bounds the wait for a held build to reach its wait
// on the held snapshot, and for it to finish once the snapshot is released.
const heldIndexBuildDeadline = 30 * time.Second

// HeldIndexBuild is a CREATE INDEX CONCURRENTLY run by hand on a session of
// its own, as an operator would run it, that a snapshot held open keeps from
// finishing: until Finish, its index stands in the catalog invalid and
// pg_stat_progress_create_index shows the build.
type HeldIndexBuild struct {
	// PID is the backend process ID of the session running the build.
	PID uint32

	snapshot pgx.Tx
	done     chan error
	released bool // Finish released the snapshot
	ended    bool // Finish received the build's result
}

// HoldIndexBuild holds a REPEATABLE READ snapshot open on pool, runs
// createIndex, a CREATE INDEX CONCURRENTLY, on a new session to url, and
// returns once the build waits out the held snapshot (BlockedBy names the
// snapshot's session, so no other test's lock wait satisfies it). By then
// the build has created its catalog entry. The test's cleanup releases the
// snapshot and waits for the build when Finish was not called.
func HoldIndexBuild(t *testing.T, pool *pgxpool.Pool, url, createIndex string) *HeldIndexBuild {
	t.Helper()
	snapshot, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var one int
	require.NoError(t, snapshot.QueryRow(t.Context(), `SELECT 1`).Scan(&one), "take the snapshot the build waits out")
	builder, err := pgx.Connect(t.Context(), url)
	if err != nil {
		assert.NoError(t, snapshot.Rollback(context.WithoutCancel(t.Context())))
		require.NoError(t, err, "connect the build's session")
	}
	b := &HeldIndexBuild{PID: builder.PgConn().PID(), snapshot: snapshot, done: make(chan error, 1)}
	// Cleanups run last-registered first: the snapshot is released and the
	// build waited for, then the build's session is closed.
	t.Cleanup(func() { assert.NoError(t, builder.Close(context.WithoutCancel(t.Context()))) })
	t.Cleanup(func() {
		if !b.released {
			assert.NoError(t, snapshot.Rollback(context.WithoutCancel(t.Context())))
		}
		if !b.ended {
			// The test's context is cancelled by now, which cancels a
			// build still running, so its error is the cancellation and is
			// only logged; its invalid index goes with the test's schema.
			select {
			case buildErr := <-b.done:
				t.Logf("held index build ended: %v", buildErr)
			case <-time.After(heldIndexBuildDeadline):
				t.Errorf("the held index build did not end within %s of the test's cleanup", heldIndexBuildDeadline)
			}
		}
	})
	go func() {
		_, buildErr := builder.Exec(t.Context(), createIndex)
		b.done <- buildErr
	}()
	require.Eventually(t, func() bool {
		blocked, err := BlockedBy(t.Context(), pool, snapshot.Conn().PgConn().PID())
		return err == nil && blocked
	}, heldIndexBuildDeadline, 20*time.Millisecond, "the build must be waiting out the held snapshot")
	return b
}

// Finish releases the held snapshot and requires the build to finish
// without error.
func (b *HeldIndexBuild) Finish(t *testing.T) {
	t.Helper()
	// The snapshot counts as released only once its rollback succeeds, so a
	// failed rollback leaves it to the cleanup, which returns its connection.
	require.NoError(t, b.snapshot.Rollback(t.Context()))
	b.released = true
	select {
	case err := <-b.done:
		b.ended = true
		require.NoError(t, err, "the build finishes once the snapshot is released")
	case <-time.After(heldIndexBuildDeadline):
		t.Fatalf("the build did not finish within %s of the snapshot's release", heldIndexBuildDeadline)
	}
}

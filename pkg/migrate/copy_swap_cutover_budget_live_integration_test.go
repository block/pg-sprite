package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/verdict"
)

// liveReader is a transaction that reads the workload table and stays
// open, holding the ACCESS SHARE lock every reader takes, until released.
type liveReader struct {
	mu   sync.Mutex
	conn *pgx.Conn
	pid  uint32
	err  error
}

// open starts the reader on its own connection to url. A failure is kept
// for the test's goroutine to report, since open runs on the run's.
func (r *liveReader) open(ctx context.Context, url, qualified string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		r.err = fmt.Errorf("connect the reader: %w", err)
		return
	}
	r.conn = conn
	if _, err := conn.Exec(ctx, "BEGIN"); err != nil {
		r.err = fmt.Errorf("begin the reader: %w", err)
		return
	}
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid() FROM `+qualified+` LIMIT 1`).Scan(&r.pid); err != nil {
		r.err = fmt.Errorf("read under the reader: %w", err)
	}
}

// release closes the reader's connection, which rolls its transaction
// back, and returns its backend; a reader that failed to open fails the
// test.
func (r *liveReader) release(t *testing.T) uint32 {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != nil {
		assert.NoError(t, r.conn.Close(context.WithoutCancel(t.Context())))
		r.conn = nil
	}
	require.NoError(t, r.err)
	return r.pid
}

// watchHolderWait polls tracker until stopped and keeps the first wait
// outside the lock queue it reports.
func watchHolderWait(t *testing.T, tracker *progress.Tracker) (stop func() *progress.LockHolderWait) {
	t.Helper()
	const holderWaitPoll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	var (
		wg   sync.WaitGroup
		seen *progress.LockHolderWait
	)
	wg.Go(func() {
		ticker := time.NewTicker(holderWaitPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			snap, err := tracker.Progress(ctx)
			if err != nil {
				continue
			}
			if wait := snap.Detail.LockHolderWait; wait != nil && seen == nil {
				copied := *wait
				seen = &copied
			}
		}
	})
	t.Cleanup(func() { cancel(); wg.Wait() })
	return func() *progress.LockHolderWait {
		cancel()
		wg.Wait()
		return seen
	}
}

// A reader that holds the table through a live run's cutover stops the run
// in the window a tightened budget sets: two attempts of one second and
// the half-second backoff between them, 2.5s, instead of the default 20s.
// The run waits that long outside the lock queue, its stream still
// applied, and reports the wait on its tracker with exactly that limit;
// the reader outlasts it, so the run stops before its row says cutover,
// with no lock requested and the lock budget's code. The slot and the row
// stay for the next run to resume from once the reader is gone.
func TestRunCopySwapLiveCutoverStopsWithinATightenedBudget(t *testing.T) {
	f := newLiveFixture(t, testutil.WorkloadShape{})
	const tightenedWindow = 2*time.Second + 500*time.Millisecond

	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	reader := &liveReader{}
	t.Cleanup(func() { reader.release(t) })

	opts := f.options()
	opts.Progress = tracker
	opts.CopySwap.CutoverLockAttempts = 2
	opts.CopySwap.CutoverLockTimeout = time.Second
	opts.CopySwap.OnCheckpoint = func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseVerifying {
			reader.open(ctx, f.url, f.table.Qualified())
		}
		return nil
	}
	stopWatch := watchHolderWait(t, tracker)

	v, runErr := migrate.Run(t.Context(), f.pool, parseOne(t, fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN amount TYPE numeric(14,4)`, f.table.Qualified())), opts)
	wait := stopWatch()
	readerPID := reader.release(t)

	holder, ok := errors.AsType[*executor.LingeringHolderError](runErr)
	require.True(t, ok, "the run stops on the reader, with no lock requested: %v", runErr)
	assert.Equal(t, readerPID, holder.PID)
	assert.Equal(t, f.table.Schema+"."+f.table.Table, holder.Table)
	assert.LessOrEqual(t, holder.Watched, tightenedWindow, "the wait ran no longer than the tightened window")
	require.NotNil(t, wait, "the run reported its wait outside the lock queue on the tracker")
	assert.Equal(t, tightenedWindow, wait.Limit, "the wait's limit is the tightened budget's window, not the default 20s")
	assert.Equal(t, readerPID, wait.PID)

	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	store, err := checkpoint.NewStore(f.pool, checkpoint.Options{})
	require.NoError(t, err)
	row, err := store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase, "the run stopped before its row said cutover")
}

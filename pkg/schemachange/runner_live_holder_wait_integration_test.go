package schemachange_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here hold the workload table with a reader as a live run
// reaches its cutover, and drive the run's wait outside the lock queue
// from the tracker the run reports it on: the reader is released, and the
// latency writer started, only once the run has reported waiting on it.

// latencyWriter inserts into the workload table on a connection of its own
// until stopped and records the slowest insert. Each insert runs under its
// own bound, so a writer queued behind a lock request is a slow insert
// rather than a hung test.
type latencyWriter struct {
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	err     error
	writes  int
	slowest time.Duration
}

// latencyWriterInterval is the pause between the latency writer's inserts.
const latencyWriterInterval = 10 * time.Millisecond

// latencyUniqBase is where the latency writer's unique keys start, clear of
// the seeded rows' and the source writer's.
const latencyUniqBase = 300001

// startLatencyWriter starts a latencyWriter whose keys count up from base.
func (f reconcileFixture) startLatencyWriter(t *testing.T, base int) *latencyWriter {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), f.cfg.URL)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	w := &latencyWriter{cancel: cancel}
	insert := fmt.Sprintf(`INSERT INTO %s (uniq, amount, label, blob) VALUES ($1, 1, 'probe', 'x')`, f.table.Qualified())
	w.wg.Go(func() {
		defer func() { assert.NoError(t, conn.Close(context.WithoutCancel(ctx))) }()
		for i := 0; ctx.Err() == nil; i++ {
			stmtCtx, done := context.WithTimeout(context.WithoutCancel(ctx), writerStatementBound)
			began := time.Now()
			_, err := conn.Exec(stmtCtx, insert, base+i)
			took := time.Since(began)
			done()
			if err != nil {
				w.err = fmt.Errorf("probe insert: %w", err)
				return
			}
			w.writes++
			w.slowest = max(w.slowest, took)
			if sleepFor(ctx, latencyWriterInterval) != nil {
				return
			}
		}
	})
	t.Cleanup(func() { cancel(); w.wg.Wait() })
	return w
}

// stop ends the writer and returns how many inserts it made and the
// slowest; a writer that failed fails the test.
func (w *latencyWriter) stop(t *testing.T) (writes int, slowest time.Duration) {
	t.Helper()
	w.cancel()
	w.wg.Wait()
	require.NoError(t, w.err)
	return w.writes, w.slowest
}

// baselineInsertLatency is the slowest of a run of inserts with nothing
// holding the table, the writer's latency the run is measured against.
func (f reconcileFixture) baselineInsertLatency(t *testing.T) time.Duration {
	t.Helper()
	w := f.startLatencyWriter(t, latencyUniqBase-1000)
	require.Eventually(t, func() bool { return f.probeRows(t) >= 50 }, time.Minute, latencyWriterInterval)
	_, slowest := w.stop(t)
	f.exec(t, `DELETE FROM %s WHERE label = 'probe'`)
	return slowest
}

// probeRows counts the latency writer's rows in the live table.
func (f reconcileFixture) probeRows(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s WHERE label = 'probe'`, f.table.Qualified())).Scan(&n))
	return n
}

// readerAtVerifying returns an AfterCheckpoint hook that opens a reader on
// the workload table at the run's verifying save, after the catch-up and
// before the live pass, so the reader holds the table when the run reaches
// its cutover. The reader's backend and release are set on reader.
func (f reconcileFixture) readerAtVerifying(t *testing.T, reader *heldReader) func(context.Context, checkpoint.Checkpoint) error {
	return func(_ context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseVerifying && reader.release == nil {
			reader.pid, reader.release = holdReader(t, f.cfg.URL, f.table.Qualified())
		}
		return nil
	}
}

// heldReader is a reader holdReader opened.
type heldReader struct {
	pid     uint32
	release func()
}

// onHolderWait returns a Sleep that, the first time the run's tracker
// reports a wait outside the lock queue, records the holder it names and
// calls act, then waits on the wall clock as an uninjected Sleep does.
func onHolderWait(tracker *progress.Tracker, reported *progress.LockHolderWait, act func()) func(context.Context, time.Duration) error {
	var once sync.Once
	return func(ctx context.Context, d time.Duration) error {
		snap, err := tracker.Progress(ctx)
		if err != nil {
			return err
		}
		if wait := snap.Detail.LockHolderWait; wait != nil {
			once.Do(func() {
				*reported = *wait
				act()
			})
		}
		return sleepFor(ctx, d)
	}
}

// newRunTracker is a tracker for a one-step run, started.
func newRunTracker(t *testing.T) *progress.Tracker {
	t.Helper()
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	tracker.Start(1, progress.OperationCopy)
	return tracker
}

// A reader that holds the source for longer than the cutover's attempts
// and backoffs would last stops the live run before its swap requests any
// lock, so the application's writes never queue behind the swap: a writer
// that inserts throughout the wait sees no insert slower than half the
// swap's lock timeout, a timeout set well above the writer's own baseline
// latency, where a request queued behind the reader would have held each
// insert for the whole lock timeout. The stop names the reader's backend,
// leaves the row in verifying and the slot in place, and once the reader
// has gone the same statement resumes to done with every row the writer
// inserted (TM-1).
func TestRunnerStopsALiveCutoverWithoutQueueingWritesBehindAReader(t *testing.T) {
	const seeded = 2500
	f := newDecodingFixture(t, seeded)
	baseline := f.baselineInsertLatency(t)
	lockTimeout := max(time.Second, 20*baseline)
	t.Logf("baseline insert latency %s, swap lock timeout %s", baseline, lockTimeout)

	tracker := newRunTracker(t)
	var reader heldReader
	var reported progress.LockHolderWait
	var writer *latencyWriter
	r, err := schemachange.NewRunner(f.cfg, f.store, liveRunOptions(schemachange.RunOptions{
		Tracker:         tracker,
		Step:            1,
		AfterCheckpoint: f.readerAtVerifying(t, &reader),
		Cutover: schemachange.CutoverOptions{
			Options:      schemachange.Options{LockTimeout: lockTimeout},
			LockAttempts: 2,
			LockBackoff:  100 * time.Millisecond,
			Sleep: onHolderWait(tracker, &reported, func() {
				writer = f.startLatencyWriter(t, latencyUniqBase)
			}),
		},
	}))
	require.NoError(t, err)
	_, err = r.Run(t.Context(), f.pool, f.target, f.liveStatement(t))

	var holder *executor.LingeringHolderError
	require.ErrorAs(t, err, &holder, "the run stops naming the reader")
	assert.NotErrorIs(t, err, schemachange.ErrCutoverRolledBack, "no swap was attempted")
	require.NotNil(t, writer, "the run reported waiting on the reader")
	writes, slowest := writer.stop(t)
	t.Logf("%d inserts during the wait, slowest %s", writes, slowest)
	assert.Equal(t, reader.pid, reported.PID, "progress named the reader while the run waited")
	assert.Equal(t, f.table.Schema+"."+f.table.Table, reported.Table)
	assert.Equal(t, reader.pid, holder.PID)
	assert.Equal(t, holderApplication, holder.ApplicationName)
	assert.Equal(t, "idle in transaction", holder.State)
	assert.Greater(t, writes, 10, "the writer inserted throughout the wait")
	assert.Less(t, slowest, lockTimeout/2, "no insert queued behind a lock request (baseline %s)", baseline)

	row, err := f.store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase, "the run stopped before its row said cutover")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, f.target.DecodingName())
	require.NoError(t, err)
	assert.True(t, found, "the slot is kept for the resume")

	reader.release()
	result, err := f.runLive(t, schemachange.RunOptions{})
	require.NoError(t, err)
	f.assertLiveDone(t, result)
	assert.Equal(t, writes, f.probeRows(t), "every insert the writer made is in the live table")
}

// A reader that holds the source when the live run reaches its cutover,
// and lets go while the run waits, lets the same run swap: the run waits
// outside the lock queue, reports the reader as the holder, and once the
// reader has gone its first attempt takes the lock.
func TestRunnerCutsOverOnceAReaderEndsMidWait(t *testing.T) {
	const seeded = 2500
	f := newDecodingFixture(t, seeded)

	tracker := newRunTracker(t)
	var reader heldReader
	var reported progress.LockHolderWait
	r, err := schemachange.NewRunner(f.cfg, f.store, liveRunOptions(schemachange.RunOptions{
		Tracker:         tracker,
		Step:            1,
		AfterCheckpoint: f.readerAtVerifying(t, &reader),
		Cutover: schemachange.CutoverOptions{
			Sleep: onHolderWait(tracker, &reported, func() { reader.release() }),
		},
	}))
	require.NoError(t, err)
	result, err := r.Run(t.Context(), f.pool, f.target, f.liveStatement(t))
	require.NoError(t, err)

	f.assertLiveDone(t, result)
	assert.Equal(t, reader.pid, reported.PID, "the run waited on the reader")
	assert.Equal(t, 1, result.Swapped.Attempts, "the swap requested its lock once, after the reader had gone")
}

package schemachange_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// lockWaitWatch samples pg_locks while a discard runs, collecting every
// lock request on the watched relations that the server has not granted:
// a session queued at the head of a relation's lock queue, which every
// later reader and writer of the relation would queue behind.
type lockWaitWatch struct {
	done    chan struct{}
	wg      sync.WaitGroup
	samples int
	waits   []string
}

// watchLockWaits starts sampling pg_locks every ten milliseconds for
// requests on the relations of the given OIDs that are not granted, until
// stop is called.
func watchLockWaits(t *testing.T, pool *pgxpool.Pool, oids []uint32) *lockWaitWatch {
	t.Helper()
	w := &lockWaitWatch{done: make(chan struct{})}
	w.wg.Go(func() {
		const sampleInterval = 10 * time.Millisecond
		tick := time.NewTicker(sampleInterval)
		defer tick.Stop()
		for {
			rows, err := pool.Query(t.Context(), `
				SELECT l.pid, l.mode, l.relation
				FROM pg_locks l
				WHERE l.locktype = 'relation'
				  AND l.relation = ANY ($1::oid[])
				  AND NOT l.granted`, oids)
			if !assert.NoError(t, err, "sample pg_locks") {
				return
			}
			for rows.Next() {
				var pid int32
				var mode string
				var relation uint32
				if !assert.NoError(t, rows.Scan(&pid, &mode, &relation)) {
					rows.Close()
					return
				}
				w.waits = append(w.waits, fmt.Sprintf("backend %d waits for %s on relation %d", pid, mode, relation))
			}
			assert.NoError(t, rows.Err())
			w.samples++
			select {
			case <-w.done:
				return
			case <-tick.C:
			}
		}
	})
	return w
}

// stop ends the sampling and returns how many samples were read and every
// ungranted request they saw.
func (w *lockWaitWatch) stop() (int, []string) {
	close(w.done)
	w.wg.Wait()
	return w.samples, w.waits
}

// discardRunner builds a Runner over the fixture's database and store for
// a discard under opts.
func (f runnerFixture) discardRunner(t *testing.T, opts schemachange.RunOptions) *schemachange.Runner {
	t.Helper()
	r, err := schemachange.NewRunner(f.cfg, f.store, opts)
	require.NoError(t, err)
	return r
}

// A quiesced run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// stops while it verifies, leaving the shadow, the write fence on orders,
// and its row, and a report then holds ACCESS SHARE on orders in a
// transaction left open. The discard, under a one-second lock timeout,
// drops the shadow at once: DROP TABLE on the shadow locks nothing of
// orders, so the reader does not hold it up. Taking the fence off is DROP
// TRIGGER, which takes ACCESS EXCLUSIVE on orders, so the discard first
// waits outside the lock queue for the reader to leave, for the one-second
// lock timeout, and the reader outlasts it: the discard stops with the
// lingering-holder error naming the reader, under the lock budget's code,
// having never requested the fence's lock, so pg_locks shows no request on
// orders or the shadow waiting at any point and the reader's queries, and
// anyone else's, never queued behind the discard (LK-2). The fence and the
// row stand. Once the reader has gone, a second discard takes the fence off
// and deletes the row, and orders takes writes again.
func TestRunnerDiscardStopsWithoutQueueingWhenAReaderOutlastsTheWait(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	require.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, shape))
	shadow := schemachange.ShadowName(f.schema, "orders")
	watched := []uint32{f.relationOID(t, "orders"), f.relationOID(t, shadow)}
	readerPID, release := holdReader(t, f.cfg.URL, pgx.Identifier{f.schema, "orders"}.Sanitize())

	const lockTimeout = time.Second
	r := f.discardRunner(t, schemachange.RunOptions{Shadow: schemachange.Options{LockTimeout: lockTimeout}})
	watch := watchLockWaits(t, f.pool, watched)
	started := time.Now()
	discarded, err := r.Discard(t.Context(), f.pool, shape)
	elapsed := time.Since(started)
	samples, waits := watch.stop()

	var holder *executor.LingeringHolderError
	require.ErrorAs(t, err, &holder, "the reader outlasted the wait: %v", err)
	assert.Equal(t, readerPID, holder.PID)
	assert.Equal(t, f.schema+".orders", holder.Table)
	assert.Equal(t, "idle in transaction", holder.State)
	assert.Equal(t, holderApplication, holder.ApplicationName)
	assert.GreaterOrEqual(t, holder.Watched, lockTimeout/2, "the wait watched the reader for most of the lock timeout")
	assert.Less(t, elapsed, dbconn.DefaultLockTimeout, "the wait lasted the discard's lock timeout, not the default")
	assert.Equal(t, executor.CodeBudgetLockExceeded, executor.OutcomeCode(err))
	assert.False(t, errors.As(err, new(*pgconn.PgError)), "the fence's lock was never requested, so the server never refused one")
	assert.GreaterOrEqual(t, samples, 10, "pg_locks was sampled throughout the second-long wait")
	assert.Empty(t, waits, "no lock request on orders or the shadow waited behind the reader")
	assert.Equal(t, schemachange.Discarded{
		Schema: f.schema,
		Table:  "orders",
		Shadow: shadow,
	}, discarded, "the shadow, which the reader does not hold, was dropped before the wait")
	assert.Equal(t, leftoverState{Fence: true, Row: true}, readLeftovers(t, f.pool, shape),
		"the fence and the row stand for a second discard")

	held, err := r.Discard(t.Context(), f.pool, shape)
	require.ErrorAs(t, err, &holder, "the same reader still holds orders: %v", err)
	assert.Equal(t, readerPID, holder.PID)
	assert.Equal(t, schemachange.Discarded{Schema: f.schema, Table: "orders"}, held,
		"a second discard while the reader holds orders finds no shadow and drops nothing")
	assert.Equal(t, leftoverState{Fence: true, Row: true}, readLeftovers(t, f.pool, shape))

	release()
	again, err := r.Discard(t.Context(), f.pool, shape)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		WriteFence: true,
	}, again, "the second discard takes off the fence and deletes the row the first left")
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
	f.assertWritable(t, "orders")
	assert.True(t, f.hasColumn(t, "orders", "note"), "the discard does not run the change")
}

// A reader that leaves while the fence removal waits outside the lock
// queue costs the discard nothing but the wait: the same stopped run, the
// same open report on orders, and the reader lets go during the wait's
// first sleep between two reads of pg_locks. The read after it finds orders
// free, and the fence comes off in the same discard, which drops the
// shadow, the fence, and the row, with no request on orders or the shadow
// ever waiting in the lock queue (LK-2).
func TestRunnerDiscardTakesTheFenceOffOnceAReaderLeavesWithinTheWait(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shadow := schemachange.ShadowName(f.schema, "orders")
	watched := []uint32{f.relationOID(t, "orders"), f.relationOID(t, shadow)}
	_, release := holdReader(t, f.cfg.URL, pgx.Identifier{f.schema, "orders"}.Sanitize())

	var slept []time.Duration
	r := f.discardRunner(t, schemachange.RunOptions{
		Shadow: schemachange.Options{LockTimeout: time.Second},
		Cutover: schemachange.CutoverOptions{
			Sleep: func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				release()
				return nil
			},
		},
	})
	watch := watchLockWaits(t, f.pool, watched)
	discarded, err := r.Discard(t.Context(), f.pool, shape)
	_, waits := watch.stop()

	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		Shadow:     shadow,
		WriteFence: true,
	}, discarded)
	assert.Equal(t, []time.Duration{200 * time.Millisecond}, slept,
		"one gap between two reads of the lock holders, after which the reader was gone")
	assert.Empty(t, waits, "no lock request on orders or the shadow waited in the lock queue")
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
	f.assertWritable(t, "orders")
}

// The wait outside the lock queue watches readers and writers only. A
// session holding SHARE UPDATE EXCLUSIVE on orders, as VACUUM or a
// concurrent index build does, is neither, so the wait finds orders free
// and the fence removal requests ACCESS EXCLUSIVE, which that session
// blocks. The request gives way at the discard's one-second lock timeout
// with the server's lock-timeout error, typed as the lock budget's stop,
// not a hang and not the lingering-holder stop, and the fence and the row
// stand. Once the session has gone, a second discard takes the fence off
// and deletes the row.
func TestRunnerDiscardGivesWayToAHolderTheWaitDoesNotCover(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	release := f.holdShareUpdateExclusive(t, "orders")

	const lockTimeout = time.Second
	r := f.discardRunner(t, schemachange.RunOptions{Shadow: schemachange.Options{LockTimeout: lockTimeout}})
	started := time.Now()
	_, err = r.Discard(t.Context(), f.pool, shape)
	elapsed := time.Since(started)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the fence's lock request met the maintenance lock: %v", err)
	assert.Equal(t, "55P03", pgErr.Code)
	var budget *executor.BudgetError
	require.ErrorAs(t, err, &budget, "the server's lock timeout carries the lock budget's typed stop")
	assert.Equal(t, executor.CauseLock, budget.Cause)
	assert.Equal(t, lockTimeout, budget.Budget, "the budget named is the discard's lock timeout")
	assert.Equal(t, executor.CodeBudgetLockExceeded, executor.OutcomeCode(err))
	assert.False(t, errors.As(err, new(*executor.LingeringHolderError)), "the wait does not watch a SHARE UPDATE EXCLUSIVE holder")
	assert.Less(t, elapsed, dbconn.DefaultLockTimeout, "the request gave way at the discard's lock timeout")
	assert.Equal(t, leftoverState{Fence: true, Row: true}, readLeftovers(t, f.pool, shape),
		"the shadow is dropped; the fence and the row stand for a second discard")

	release()
	again, err := r.Discard(t.Context(), f.pool, shape)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		WriteFence: true,
	}, again)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
	f.assertWritable(t, "orders")
}

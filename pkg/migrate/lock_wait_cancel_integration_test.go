package migrate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here hold a table with a reader or writer left idle in its
// transaction, start a step whose wait outside the lock queue sees it, and
// cancel the caller's context while the step still waits. The step never
// requested its lock, so each front door reports the caller's cancellation
// (cancelled-by-caller) with a detail that says the step was not attempted,
// never the execution-failed of a step that ran and rolled back.

// longHolderWait outlasts the tests: the wait ends on the cancel, never by
// running out on the holder.
const longHolderWait = time.Minute

// cancelWhileWaiting returns a context the caller's run uses and the
// tracker that run reports to. The context is cancelled as soon as the
// tracker reports the step waiting outside the lock queue, and the
// returned func reports whether that happened.
func cancelWhileWaiting(t *testing.T) (context.Context, *progress.Tracker, func() bool) {
	t.Helper()
	const holderWaitPoll = 10 * time.Millisecond
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	var (
		wg     sync.WaitGroup
		waited bool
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
			if snap.Detail.LockHolderWait != nil {
				waited = true
				cancel()
				return
			}
		}
	})
	t.Cleanup(func() { cancel(); wg.Wait() })
	return ctx, tracker, func() bool { wg.Wait(); return waited }
}

// ADD COLUMN runs as written. The caller cancels while the step waits
// outside the lock queue behind a reader of orders: the failed verdict
// carries cancelled-by-caller, says the step was not attempted, and
// coupon_code was not added.
func TestRunReportsANativeStepCancelledInItsLockWaitAsNotAttempted(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.holdReader(t, "orders")
	ctx, tracker, waited := cancelWhileWaiting(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = longHolderWait
	opts.Progress = tracker
	st, err := statement.ParseOne(f.inSchema(`ALTER TABLE {schema}.orders ADD COLUMN coupon_code text`))
	require.NoError(t, err)

	v, err := Run(ctx, f.pool, st, opts)
	require.True(t, waited(), "the step was waiting outside the lock queue when it was cancelled")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
	assert.Contains(t, v.Detail, "the step was not attempted")
	assert.Equal(t, 1, v.FailedStep, "the statement runs as a sequence of one step")
	assert.Empty(t, v.ExecutedSQL, "nothing committed")
	assert.False(t, f.hasColumn(t, "orders", "coupon_code"), "nothing was executed")
}

// SET NOT NULL runs as a safer sequence whose first step adds a NOT VALID
// CHECK under a brief ACCESS EXCLUSIVE lock. The caller cancels while that
// step waits behind a reader of orders: the sequence fails at step 1 with
// cancelled-by-caller, nothing committed, and the detail says the step was
// not attempted.
func TestRunReportsASaferSequenceStepCancelledInItsLockWaitAsNotAttempted(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.holdReader(t, "orders")
	ctx, tracker, waited := cancelWhileWaiting(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = longHolderWait
	opts.Progress = tracker
	st, err := statement.ParseOne(f.inSchema(`ALTER TABLE {schema}.orders ALTER COLUMN note SET NOT NULL`))
	require.NoError(t, err)

	v, err := Run(ctx, f.pool, st, opts)
	require.True(t, waited(), "the step was waiting outside the lock queue when it was cancelled")
	_, isWait := errors.AsType[*executor.LockWaitError](err)
	require.True(t, isWait, "want a *executor.LockWaitError, got %T: %v", err, err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
	assert.Equal(t, 1, v.FailedStep)
	assert.Empty(t, v.ExecutedSQL, "nothing committed")
	assert.Contains(t, v.Detail, "the step was not attempted")
}

// A desired-state create of
//
//	CREATE TABLE order_notes (
//		id       bigint PRIMARY KEY,
//		order_id bigint REFERENCES orders (id)
//	)
//
// takes SHARE ROW EXCLUSIVE on orders for its foreign key, so it waits
// outside the lock queue behind a transaction that has written to orders.
// The caller cancels during that wait: the verdict carries
// cancelled-by-caller, says the step was not attempted, and order_notes
// was not created.
func TestRunDesiredReportsACreateCancelledInItsLockWaitAsNotAttempted(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.holdWriter(t, "orders")
	ctx, tracker, waited := cancelWhileWaiting(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = longHolderWait
	opts.Progress = tracker
	desired, err := statement.ParseDesired(`
		CREATE TABLE order_notes (
			id       bigint PRIMARY KEY,
			order_id bigint REFERENCES orders (id)
		);`)
	require.NoError(t, err)

	res, err := RunDesired(ctx, f.pool, DesiredRequest{Schema: f.schema, Desired: desired}, opts)
	require.True(t, waited(), "the create was waiting outside the lock queue when it was cancelled")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	v := res.Verdicts[0]
	assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
	assert.Contains(t, v.Detail, "the step was not attempted")
	var created bool
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT to_regclass($1) IS NOT NULL`, f.schema+".order_notes").Scan(&created))
	assert.False(t, created, "nothing was created")
}

// The control: ADD COLUMN of a column orders already has runs its attempt,
// which the server rejects (42701) and rolls back. That step ran, so the
// verdict keeps execution-failed and does not say the step was not
// attempted.
func TestRunKeepsExecutionFailedForANativeStepThatRanAndRolledBack(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`ALTER TABLE {schema}.orders ADD COLUMN note text`))
	require.NoError(t, err)

	v, err := Run(t.Context(), f.pool, st, DefaultOptions())
	require.Error(t, err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	assert.Equal(t, "42701", v.SQLState)
	assert.Equal(t, 1, v.FailedStep)
	assert.NotContains(t, v.Detail, "not attempted")
}

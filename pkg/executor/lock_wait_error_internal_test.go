package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
)

// A caller that stops while the step waits outside the lock queue behind
// a reader of
//
//	SELECT count(*) FROM <schema>.t
//
// ends the wait before the step requests its lock. The wait returns a
// *LockWaitError, so a front door can say no attempt ran, and the cause
// still answers context.Canceled, and ErrCancelledByCaller, so its code is
// cancelled-by-caller; it is not a *LingeringHolderError, since
// the wait did not run out on the reader.
func TestAwaitLockQueueStoppedByItsCallerReturnsALockWaitError(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	clock := fake.clock()
	clock.sleep = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	err = awaitLockQueue(ctx, f.admin, tables, time.Minute, clock, func(*progress.LockHolderWait) {})

	waitErr, ok := errors.AsType[*LockWaitError](err)
	require.True(t, ok, "want a *LockWaitError, got %T: %v", err, err)
	assert.ErrorIs(t, waitErr, context.Canceled)
	assert.ErrorIs(t, waitErr, ErrCancelledByCaller, "the caller's own cancellation")
	assert.Equal(t, CodeCancelledByCaller, OutcomeCode(err), "as a cancel during the attempt answers")
	_, lingering := errors.AsType[*LingeringHolderError](err)
	assert.False(t, lingering, "the wait did not run out on the reader")
}

// A caller's deadline that ends the wait is the caller's own stop too, as
// a cancel is: the wait returns a *LockWaitError reporting
// cancelled-by-caller, not lock-wait-failed, which would send the caller to
// investigate a timeout it set itself.
func TestAwaitLockQueueEndedByItsCallersDeadlineReportsCancelledByCaller(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	clock := fake.clock()
	clock.sleep = func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}
	err = awaitLockQueue(ctx, f.admin, tables, time.Minute, clock, func(*progress.LockHolderWait) {})

	waitErr, ok := errors.AsType[*LockWaitError](err)
	require.True(t, ok, "want a *LockWaitError, got %T: %v", err, err)
	assert.ErrorIs(t, waitErr, context.DeadlineExceeded)
	assert.Equal(t, CodeCancelledByCaller, OutcomeCode(err))
}

// LockWaitError.Code reports a breach in its cause before the caller's
// cancel beside it, called directly as an exported method, not only
// through OutcomeCode, which checks for a breach first on its own.
func TestLockWaitErrorCodeReportsABreachBesideACallerCancel(t *testing.T) {
	breach := &LockWaitError{Err: fmt.Errorf("%w: read lock holders", ErrInvariantViolation)}
	assert.Equal(t, CodeInvariantViolation, breach.Code())
	both := &LockWaitError{Err: fmt.Errorf("%w: %w: %w", ErrCancelledByCaller, ErrInvariantViolation, context.Canceled)}
	assert.Equal(t, CodeInvariantViolation, both.Code(), "a breach outranks the caller's cancel")
}

// A wait whose read of pg_locks fails, here on a pool that is already
// closed, ends before the step requests its lock: it returns a
// *LockWaitError whose cause is the failed read, not a context error, and
// whose code is lock-wait-failed.
func TestAwaitLockQueueWhoseReadFailsReturnsALockWaitError(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)
	closed, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.url})
	require.NoError(t, err)
	closed.Close()

	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	err = awaitLockQueue(t.Context(), closed, tables, time.Minute, fake.clock(), func(*progress.LockHolderWait) {})

	waitErr, ok := errors.AsType[*LockWaitError](err)
	require.True(t, ok, "want a *LockWaitError, got %T: %v", err, err)
	assert.NotErrorIs(t, waitErr, context.Canceled)
	assert.NotErrorIs(t, waitErr, context.DeadlineExceeded)
	assert.Equal(t, CodeLockWaitFailed, OutcomeCode(err), "a step that never ran, not execution-failed")
}

// A wait that runs out on a reader of
//
//	SELECT count(*) FROM <schema>.t
//
// decided: the reader is in the way, so it returns the
// *LingeringHolderError naming it, and that is not a *LockWaitError.
func TestAwaitLockQueueRunOutOnAReaderIsNotALockWaitError(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	reader := holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	err = awaitLockQueue(t.Context(), f.admin, tables, time.Second, fake.clock(), func(*progress.LockHolderWait) {})

	holder, lingering := errors.AsType[*LingeringHolderError](err)
	require.True(t, lingering, "want a *LingeringHolderError, got %T: %v", err, err)
	assert.Equal(t, uint32(reader), holder.PID)
	_, waited := errors.AsType[*LockWaitError](err)
	assert.False(t, waited, "a wait that ran out on a holder is not a failed wait")
}

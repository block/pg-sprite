package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// A caller that stops while the step waits outside the lock queue behind
// a reader of
//
//	SELECT count(*) FROM <schema>.t
//
// ends the wait before the step requests its lock. The wait returns a
// *LockWaitError, so a front door can say no attempt ran, and the cause
// still answers context.Canceled; it is not a *LingeringHolderError, since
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
	_, lingering := errors.AsType[*LingeringHolderError](err)
	assert.False(t, lingering, "the wait did not run out on the reader")
}

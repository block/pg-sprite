package executor

import (
	"errors"
	"fmt"
)

// LockWaitError is a wait outside the lock queue that ended before it
// decided anything: the caller's context ended, or a read of pg_locks
// failed. The wait ended before it requested the lock, so the attempt it
// guarded did not run. A caller that waits once before its only attempt ran
// nothing; one that waits inside a retry loop, such as a create set or a
// cutover, may have run and rolled back earlier attempts. Err is the cause,
// which errors.Is and errors.As reach, so a cancelled wait still answers
// context.Canceled, and ErrCancelledByCaller when the caller's context
// ended.
type LockWaitError struct {
	Err error
}

// Error implements the error interface.
func (e *LockWaitError) Error() string {
	return fmt.Sprintf("the wait outside the lock queue ended before it requested the lock: %v", e.Err)
}

// Unwrap exposes the wait's cause to errors.Is and errors.As.
func (e *LockWaitError) Unwrap() error { return e.Err }

// Code returns the wait's stable code: CodeCancelledByCaller when the
// caller's context ended it, by a cancel or a deadline, and
// CodeLockWaitFailed for any other cause. A step run as written that the
// caller stops after its statement was sent reports CodeExecutionFailed
// instead, so on that route the code tells a step that never ran from one
// that ran and rolled back; on the brief-transaction route a cancelled
// statement also reports CodeCancelledByCaller, and the verdict's detail is
// what says the step was not attempted. A cause that carries an invariant
// breach reports the breach, as OutcomeCode does. The code describes this
// step only: what an operation's earlier steps left is read from what the
// operation returns, not from the code.
func (e *LockWaitError) Code() Code {
	switch {
	case errors.Is(e, ErrInvariantViolation):
		return CodeInvariantViolation
	case errors.Is(e, ErrCancelledByCaller):
		return CodeCancelledByCaller
	default:
		return CodeLockWaitFailed
	}
}

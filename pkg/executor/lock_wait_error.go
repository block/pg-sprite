package executor

import "fmt"

// LockWaitError is a wait outside the lock queue that ended before it
// decided anything: the caller's context ended, or a read of pg_locks
// failed. The wait ended before it requested the lock, so the attempt it
// guarded did not run. A caller that waits once before its only attempt ran
// nothing; one that waits inside a retry loop, such as a create set or a
// cutover, may have run and rolled back earlier attempts. Err is the cause,
// which errors.Is and errors.As reach, so a cancelled wait still answers
// context.Canceled.
type LockWaitError struct {
	Err error
}

// Error implements the error interface.
func (e *LockWaitError) Error() string {
	return fmt.Sprintf("the wait outside the lock queue ended before it requested the lock: %v", e.Err)
}

// Unwrap exposes the wait's cause to errors.Is and errors.As.
func (e *LockWaitError) Unwrap() error { return e.Err }

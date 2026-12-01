package dbconn

import (
	"context"
	"errors"
	"fmt"
)

// ErrTableLockNotHeld reports that no session holds a table's advisory lock
// at the moment a working transaction asked the server to confirm it. The
// lock session believed it held the table, so the caller about to write
// treats it as its own invariant violation.
var ErrTableLockNotHeld = errors.New("no session holds the table lock")

// TableLockHeldElsewhereError reports that a working transaction found a
// table's advisory lock granted to another backend than the lock session
// that took it: the session has lost the table and someone else holds it.
// It is an LK-1 breach, never the retry-after-a-wait refusal
// TableLockHeldError reports at acquisition, so it matches
// ErrInvariantViolation and is not a TableLockHeldError. Holder names the
// backend the server reported.
type TableLockHeldElsewhereError struct {
	Schema string
	Table  string
	Holder TableLockHolder
}

func (e *TableLockHeldElsewhereError) Error() string {
	msg := fmt.Sprintf("table lock for %s, taken by this session, is held", tableLockQualifiedName(e.Schema, e.Table))
	if e.Holder.PID == 0 {
		return msg + " by another backend"
	}
	return msg + " " + describeTableLockHolder(e.Holder)
}

// Unwrap marks the breach as ErrInvariantViolation, so errors.Is reports the
// fail-closed outcome whichever caller wraps it.
func (e *TableLockHeldElsewhereError) Unwrap() error {
	return ErrInvariantViolation
}

// Confirm re-asserts the session's table lock from inside a working
// transaction on another connection, before that transaction's first write:
// pg_locks, read on the connection about to write, must show the lock granted
// to this session's own backend. The lock and the work are deliberately on
// different sessions, so this is the one point where the server confirms that
// the session a transaction trusts is the session that actually holds the
// table.
//
// A missing lock is ErrTableLockNotHeld naming the table; a lock granted to a
// different backend is a *TableLockHeldElsewhereError naming it, which also
// matches ErrInvariantViolation, since no caller can read another holder of
// a lock its session took as anything but a breach. Confirm reports what the
// server said and leaves the refusal to the caller, which names the
// invariant it enforces once, in its own words.
func (s *TableLockSession) Confirm(ctx context.Context, conn AdvisoryLockHolder) error {
	name := tableLockQualifiedName(s.lock.Schema(), s.lock.Table())
	holder, found, err := lookupTableLockHolder(ctx, conn, s.lock.Key())
	if err != nil {
		return fmt.Errorf("confirm table lock on %s: %w", name, err)
	}
	// INV: LK-1
	if !found {
		return fmt.Errorf("%w on %s", ErrTableLockNotHeld, name)
	}
	if holder.PID != s.pid {
		return &TableLockHeldElsewhereError{Schema: s.lock.Schema(), Table: s.lock.Table(), Holder: holder}
	}
	return nil
}

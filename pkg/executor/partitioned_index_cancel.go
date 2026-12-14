// This file is what a partitioned index build does when it is stopped
// mid-build: by its caller, whose context ends (cancelled or past its
// deadline), or from outside, by Tracker.CancelBuild or an operator's
// pg_cancel_backend on one of the build's sessions. A stop keeps the build
// resumable, so the leaf partitions' indexes stay for the rerun, which
// proves a failed build's leftover abandoned and builds it again. A unique
// build's ON ONLY indexes are different: they build nothing a rerun needs,
// yet while one stands invalid it still acts, because PostgreSQL gives every
// partition created or attached later a valid unique index cloned from it.
// So after the stop the build drops each ON ONLY index it created that no
// partition index is attached to, with the data-fault unwind's proof and
// drop (partitioned_index_unwind.go), on the capped cleanup context
// runUnderParentLockThen gives it, and names what it leaves.
//
// An outside cancel ends a statement on one of the pool's sessions, never
// the table lock's: the lock is held on a dedicated session of its own,
// which Tracker.CancelBuild never signals and pg_cancel_backend on a build
// session does not reach. The drop still proves the lock held by that
// session inside its own transaction, and a lock already reported lost
// drops nothing.

package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// PartitionedIndexCancelError is the partitioned index build's error when
// it was stopped mid-build, by its caller or from outside, and says what the
// build removed afterwards. It matches the step's own error (Err), which
// carries ErrCancelledByCaller or ErrCancelledExternally, and, for a stop by
// the caller, the cause the caller's context ended with (Cause):
// context.Canceled, context.DeadlineExceeded, or the caller's own cause.
// Its code is cancelled-by-caller when the caller stopped the build, and
// cancelled-externally when Tracker.CancelBuild or an operator's
// pg_cancel_backend did.
//
// A unique build removes, after the stop, each ON ONLY index this run
// created (the parent's, and a sub-partitioned partition's not yet attached)
// that no partition index is attached to, within sessionCleanupTimeout of
// the stop. It never removes a leaf partition's index, which the rerun
// recovers as debris, nor an index an earlier run created. A build that is
// not unique removes nothing: its invalid parent index enforces nothing on
// the partitions created later.
type PartitionedIndexCancelError struct {
	// Err is the error of the step the stop interrupted.
	Err error
	// Cause is the cause the caller's context ended with; nil for a stop
	// from outside, which leaves the caller's context running.
	Cause error
	// Removed lists the ON ONLY indexes the build removed after the stop,
	// schema-qualified with every identifier quoted.
	Removed []string
	// Remaining lists, the same way, the ON ONLY indexes this run created
	// that are still in place after the stop: one with a partition index
	// attached, which a rerun resumes from, and one the cleanup could not
	// prove, lock, or reach within its cap, or left because the table lock
	// was lost. Each is removed with DROP INDEX and its name, which Error
	// spells out.
	Remaining []string
	// Leftovers is Remaining with each index's table and the DROP INDEX
	// that removes it, one entry per name, in the same order.
	Leftovers []PartitionedIndexLeftover
	// Unwind is why an index remains; nil when Remaining is empty. It is
	// reached through this field and not through Unwrap, so a cleanup cap
	// that ran out never reads as the caller's own deadline.
	Unwind error
}

// Error names the stop, what the build removed, and each index that remains
// with the statement that removes it.
func (e *PartitionedIndexCancelError) Error() string {
	var b strings.Builder
	if e.stoppedByCaller() {
		fmt.Fprintf(&b, "the caller stopped the partitioned index build (%v): %v", e.Cause, e.Err)
	} else {
		fmt.Fprintf(&b, "the partitioned index build was cancelled from outside it: %v", e.Err)
	}
	if len(e.Removed) > 0 {
		fmt.Fprintf(&b, "; the build removed the indexes it had created and no partition index was attached to (%s)", strings.Join(e.Removed, ", "))
	}
	if len(e.Remaining) > 0 {
		drops := make([]string, 0, len(e.Remaining))
		for _, name := range e.Remaining {
			drops = append(drops, "DROP INDEX "+name)
		}
		fmt.Fprintf(&b, "; %s remain, which a partition created later inherits as a valid unique index until a rerun finishes the build or an operator runs %s: %v",
			strings.Join(e.Remaining, ", "), strings.Join(drops, "; "), e.Unwind)
	}
	return b.String()
}

// Unwrap returns the interrupted step's error and, for a stop by the
// caller, the caller's cause.
func (e *PartitionedIndexCancelError) Unwrap() []error {
	if e.Cause == nil {
		return []error{e.Err}
	}
	return []error{e.Err, e.Cause}
}

// Code is cancelled-by-caller for a stop by the caller and
// cancelled-externally for one from outside. An invariant violation in the
// step or in the cleanup outranks it, as it does in OutcomeCode, and so does
// a COMMIT whose outcome the stop left unknown: that step must be read from
// the catalog before anything else is decided about it. The stop outranks a
// leaf's own invalid-index code, since a rerun recovers that leftover
// itself.
func (e *PartitionedIndexCancelError) Code() Code {
	if errors.Is(e.Err, ErrInvariantViolation) || errors.Is(e.Unwind, ErrInvariantViolation) {
		return CodeInvariantViolation
	}
	if _, ok := errors.AsType[*CommitOutcomeUnknownError](e.Err); ok {
		return CodeCommitOutcomeUnknown
	}
	if e.stoppedByCaller() {
		return CodeCancelledByCaller
	}
	return CodeCancelledExternally
}

// stoppedByCaller reports whether the caller's context ended, which decides
// the stop's kind even when an outside cancel came with it: the executor
// reads an ended caller context first everywhere else too.
func (e *PartitionedIndexCancelError) stoppedByCaller() bool {
	return e.Cause != nil
}

// afterStop is the build's stopCleanup: it runs after the flow stopped with
// stopErr, on the cleanup context runUnderParentLockThen gives it. A unique
// build stopped by a partition's rows unwinds as it always did, now on a
// context a cancel landing mid-unwind cannot cut short; the data fault
// outranks a stop that came with it, and with the lock lost it changes
// nothing and the lost lock decides the outcome. A stop by the caller or
// from outside gets cancelCleanup. Every other stop keeps its prefix for a
// rerun and is returned as it is.
func (f *partitionedIndexFlow) afterStop(ctx context.Context, stopErr, callerCause error, lock *dbconn.TableLockSession) error {
	if f.uniqueDataFault(stopErr) != nil {
		if lock.Err() != nil {
			return stopErr
		}
		return f.unwindUniqueDataFault(ctx, stopErr, lock)
	}
	if callerCause != nil {
		return f.cancelCleanup(ctx, stopErr, callerCause, lock)
	}
	if errors.Is(stopErr, ErrCancelledExternally) {
		return f.cancelCleanup(ctx, stopErr, nil, lock)
	}
	return stopErr
}

// cancelCleanup wraps a stop by the caller or from outside in a
// *PartitionedIndexCancelError and, for a unique build, removes the ON ONLY
// indexes this run created that no partition index is attached to: the
// parent's, when this run created it, and each sub-partitioned partition's
// the walk was inside and created. The proof and the drop are the data-fault
// unwind's (removeUnwindRoots), scoped to unattached roots, in one
// transaction that first proves the table lock held by its own session, and
// whose lock waits each stay under the session's lock_timeout, all within
// ctx's cap. With the lock already reported lost it drops nothing and names
// every root as remaining.
func (f *partitionedIndexFlow) cancelCleanup(ctx context.Context, stopErr, callerCause error, lock *dbconn.TableLockSession) error {
	out := &PartitionedIndexCancelError{Err: stopErr, Cause: callerCause}
	if !f.req.unique {
		return out
	}
	roots := f.createdOnlyIndexes()
	if len(roots) == 0 {
		return out
	}
	if lost := lock.Err(); lost != nil {
		for _, root := range roots {
			out.Remaining = append(out.Remaining, pgx.Identifier{root.schema, root.name}.Sanitize())
		}
		out.Leftovers = remainingLeftovers(roots, out.Remaining)
		out.Unwind = fmt.Errorf("%w: the table lock was lost, so nothing proves another run is excluded and the build drops nothing: %w",
			ErrPartitionedIndexUnwindUnproven, lost)
		return out
	}
	out.Removed, out.Remaining, out.Unwind = f.unwindRoots(ctx, roots, unwindUnattachedOnly, lock)
	out.Leftovers = remainingLeftovers(roots, out.Remaining)
	if out.Unwind != nil && errors.Is(context.Cause(ctx), errCleanupBudgetSpent) {
		out.Unwind = fmt.Errorf("%w (%s): %w", errCleanupBudgetSpent, sessionCleanupTimeout, out.Unwind)
	}
	return out
}

// remainingLeftovers is, for each quoted name in remaining, the root of that
// name as a leftover with its table and DROP INDEX, in remaining's order.
// unwindRoots names each root by its quoted schema and name, so every name
// in remaining is one root's.
func remainingLeftovers(roots []relationFacts, remaining []string) []PartitionedIndexLeftover {
	byName := make(map[string]relationFacts, len(roots))
	for _, root := range roots {
		byName[pgx.Identifier{root.schema, root.name}.Sanitize()] = root
	}
	var out []PartitionedIndexLeftover
	for _, name := range remaining {
		out = append(out, onlyIndexLeftover(byName[name]))
	}
	return out
}

// createdOnlyIndexes is the ON ONLY indexes this run created that are not
// yet attached: the parent's, when this run created it, and each
// sub-partitioned partition's the walk is inside and this run created.
func (f *partitionedIndexFlow) createdOnlyIndexes() []relationFacts {
	var roots []relationFacts
	if f.createdParent.oid != 0 {
		roots = append(roots, f.createdParent)
	}
	for _, sub := range f.openSubIndexes {
		if _, created := f.createdSubIndexes[sub.oid]; created {
			roots = append(roots, sub)
		}
	}
	return roots
}

// This file is what a partitioned index build does when it is stopped
// mid-build: by its caller, whose context ends, whether cancelled or past
// its deadline, or from outside, when a partition's concurrent build is
// cancelled (progress.Tracker.CancelBuild, or an operator's
// pg_cancel_backend). A stop keeps the build resumable, so the leaf
// partitions' indexes stay for the rerun, which proves a failed build's
// leftover abandoned and builds it again. A unique build's ON ONLY indexes
// are different: they build nothing a rerun needs, yet while one stands
// invalid it still acts, because PostgreSQL gives every partition created or
// attached later a valid unique index cloned from it. So after the stop the
// build drops each of its ON ONLY indexes that no partition index is
// attached to, with the data-fault unwind's proof and drop
// (partitioned_index_unwind.go), on the cleanup context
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
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// PartitionedIndexCancelError is the partitioned index build's error when it
// was stopped before it finished, and says what the build removed
// afterwards. It matches the step's own error (Err) and, for a stop by the
// caller, the cause the caller's context ended with (Cause):
// context.Canceled, context.DeadlineExceeded, or the caller's own cause. Its
// code is cancelled-by-caller, or cancelled-externally when a partition's
// build was cancelled from outside while the caller still waited (Cause is
// nil).
//
// A unique build removes, after the stop, each ON ONLY index of its own (the
// parent's, and a sub-partitioned partition's not yet attached, whether this
// run created it or resumed it) that no partition index is attached to,
// within sessionCleanupTimeout of a caller's stop. It never removes a leaf
// partition's index, which the rerun recovers as debris. A build that is not
// unique removes nothing: its invalid parent index enforces nothing on the
// partitions created later.
type PartitionedIndexCancelError struct {
	// Err is the error of the step the stop interrupted.
	Err error
	// Cause is the cause the caller's context ended with; nil when the
	// build was cancelled from outside while the caller still waited.
	Cause error
	// Removed lists the ON ONLY indexes the build removed after the stop,
	// schema-qualified with every identifier quoted.
	Removed []string
	// Kept lists, the same way, the ON ONLY indexes the build left on
	// purpose because partition indexes are attached under them, or, valid,
	// because the build finished before the stop: a rerun resumes from them
	// or only confirms them. DROP INDEX on one also drops every partition index
	// attached under it, discarding the work built before the stop.
	Kept []string
	// Remaining lists, the same way, the ON ONLY indexes of the build that
	// the cleanup could not prove, lock, or reach within its cap, or left
	// because the table lock was lost, which are still in place. Each is removed with DROP INDEX and its name, which
	// Error spells out.
	Remaining []string
	// Unwind is why an index remains; nil when Remaining is empty. It is
	// reached through this field and not through Unwrap, so a cleanup cap
	// that ran out never reads as the caller's own deadline.
	Unwind error
}

// Error names the stop, what the build removed, and each index that is kept
// or remains with the statement that removes it and what that costs.
func (e *PartitionedIndexCancelError) Error() string {
	var b strings.Builder
	if e.Cause == nil {
		fmt.Fprintf(&b, "a partition's build was cancelled from outside the executor, which stopped the partitioned index build: %v", e.Err)
	} else {
		fmt.Fprintf(&b, "the caller stopped the partitioned index build (%v): %v", e.Cause, e.Err)
	}
	if len(e.Removed) > 0 {
		fmt.Fprintf(&b, "; the build removed its indexes that no partition index was attached to (%s)", strings.Join(e.Removed, ", "))
	}
	if len(e.Kept) > 0 {
		fmt.Fprintf(&b, "; %s stay because partition indexes are attached under them, and a partition created later inherits each as a valid unique index "+
			"until a rerun finishes the build; %s would also drop the partition indexes attached under them, discarding the work built before the stop",
			strings.Join(e.Kept, ", "), dropIndexes(e.Kept))
	}
	if len(e.Remaining) > 0 {
		fmt.Fprintf(&b, "; %s remain, which a partition created later inherits as a valid unique index until a rerun finishes the build or an operator runs %s: %v",
			strings.Join(e.Remaining, ", "), dropIndexes(e.Remaining), e.Unwind)
	}
	return b.String()
}

// dropIndexes is the DROP INDEX statements for the quoted names, joined.
func dropIndexes(names []string) string {
	drops := make([]string, 0, len(names))
	for _, name := range names {
		drops = append(drops, "DROP INDEX "+name)
	}
	return strings.Join(drops, "; ")
}

// Unwrap returns the interrupted step's error and the caller's cause, when
// there is one.
func (e *PartitionedIndexCancelError) Unwrap() []error {
	if e.Cause == nil {
		return []error{e.Err}
	}
	return []error{e.Err, e.Cause}
}

// Code is cancelled-by-caller, or cancelled-externally for a stop from
// outside. An invariant violation in the step or in the cleanup outranks
// it, as it does in OutcomeCode, and so does a COMMIT whose outcome the stop
// left unknown: that step must be read from the catalog before anything else
// is decided about it. A caller's stop outranks a leaf's own invalid-index
// code, since a rerun recovers that leftover itself.
func (e *PartitionedIndexCancelError) Code() Code {
	if errors.Is(e.Err, ErrInvariantViolation) || errors.Is(e.Unwind, ErrInvariantViolation) {
		return CodeInvariantViolation
	}
	if _, ok := errors.AsType[*CommitOutcomeUnknownError](e.Err); ok {
		return CodeCommitOutcomeUnknown
	}
	if e.Cause == nil {
		return CodeCancelledExternally
	}
	return CodeCancelledByCaller
}

// afterStop is the build's stopCleanup: it runs after the flow stopped with
// stopErr, before the table lock is released, on the cleanup context
// runUnderParentLockThen gives it. A unique build stopped by a partition's
// rows unwinds as it always did, now on a context a cancel landing
// mid-unwind cannot cut short; the data fault outranks a stop that came with
// it, and with the lock lost it changes nothing and the lost lock decides the
// outcome. A stop by the caller, or a partition's build cancelled from outside,
// gets cancelCleanup: who ended the build changes nothing about which
// indexes are the build's own. Every other stop keeps its prefix for a rerun
// and is returned as it is.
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

// cancelCleanup wraps a stop in a *PartitionedIndexCancelError and, for a
// unique build, removes its ON ONLY indexes that no partition index is
// attached to: the parent's, which this run created or resumed, and each
// sub-partitioned partition's the walk was inside. The proof and the drop
// are the data-fault unwind's (removeUnwindRoots), scoped to unattached
// roots, in one transaction that first proves the table lock held by its own
// session, and whose lock waits each stay under the session's lock_timeout,
// all within ctx's cap. With the lock already reported lost it drops nothing
// and names every root as remaining.
func (f *partitionedIndexFlow) cancelCleanup(ctx context.Context, stopErr, callerCause error, lock *dbconn.TableLockSession) error {
	out := &PartitionedIndexCancelError{Err: stopErr, Cause: callerCause}
	if !f.req.unique {
		return out
	}
	roots := f.presentCancelRoots(ctx)
	if len(roots) == 0 {
		return out
	}
	if lost := lock.Err(); lost != nil {
		for _, root := range roots {
			out.Remaining = append(out.Remaining, pgx.Identifier{root.schema, root.name}.Sanitize())
		}
		out.Unwind = fmt.Errorf("%w: the table lock was lost, so nothing proves another run is excluded and the build drops nothing: %w",
			ErrPartitionedIndexUnwindUnproven, lost)
		return out
	}
	out.Removed, out.Kept, out.Remaining, out.Unwind = f.unwindRoots(ctx, roots, unwindUnattachedOnly, lock)
	if out.Unwind != nil && errors.Is(context.Cause(ctx), errCleanupBudgetSpent) {
		out.Unwind = fmt.Errorf("%w (%s): %w", errCleanupBudgetSpent, sessionCleanupTimeout, out.Unwind)
	}
	return out
}

// presentCancelRoots is the build's ON ONLY indexes the cleanup considers:
// the parent's index once the build created or resumed it, falling back to
// the one it created when the stop came before the build read it back, and
// every sub-partitioned partition's index the walk was inside. An index
// whose creating COMMIT returned an unknown outcome is among them, and one
// no longer in the catalog is left out: a create that never committed made
// nothing to remove or report. A failed read of the catalog leaves every
// index to the proof, which reports each it cannot find.
func (f *partitionedIndexFlow) presentCancelRoots(ctx context.Context) []relationFacts {
	roots := f.openOnlyIndexes()
	present, err := f.presentRoots(ctx, roots)
	if err != nil {
		return roots
	}
	return slices.DeleteFunc(roots, func(r relationFacts) bool { return !present[r.oid] })
}

// openOnlyIndexes is the build's ON ONLY indexes not yet attached, as far as
// the run knows them: the parent's once the build created or resumed it,
// falling back to the one it created when it stopped before reading it
// back, then every sub-partitioned partition's index the walk is inside,
// outermost first.
func (f *partitionedIndexFlow) openOnlyIndexes() []relationFacts {
	parent := f.parent
	if parent.oid == 0 {
		parent = f.createdParent
	}
	var roots []relationFacts
	if parent.oid != 0 {
		roots = append(roots, parent)
	}
	return append(roots, f.openSubIndexes...)
}

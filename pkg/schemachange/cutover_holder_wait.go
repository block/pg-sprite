package schemachange

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
)

// holderWaitWindow is the longest a live run waits outside the lock queue,
// with its capture still applying the stream, before it ends the capture
// and starts its swap: the time the bounded attempts would spend in the
// lock queue and backing off between them. A reader or writer that holds
// the table for longer stops the run about when the attempts would have
// run out behind it, without any attempt queueing behind it.
func (o CutoverOptions) holderWaitWindow() time.Duration {
	attempts := o.lockAttempts()
	backoffSteps := attempts * (attempts - 1) / 2
	return time.Duration(attempts)*o.lockTimeout() + time.Duration(backoffSteps)*o.lockBackoff()
}

// withHolderReport is the options with every wait outside the lock queue
// reported on tracker, which may be nil.
func (o CutoverOptions) withHolderReport(tracker *progress.Tracker) CutoverOptions {
	if tracker != nil {
		o.holderReport = tracker.SetLockHolderWait
	}
	return o
}

// awaitSwapLocks waits outside the lock queue, for at most limit, while a
// reader or writer holds the source or the shadow, the two relations the
// swap's LOCK TABLE requests ACCESS EXCLUSIVE on. It returns the
// *executor.LingeringHolderError naming the holder when one outlasts the
// limit, and the swap must then not request its lock: the request would
// wait at the head of the lock queue behind the holder, and every reader
// and writer arriving after it would wait behind the request.
//
// Only readers and writers are waited on, as for a native step: a holder
// of a stronger mode is another schema change or maintenance, which a wait
// cannot outlast, and autovacuum gives way to a lock request only once one
// is made. Those, a session queued for a lock without one granted, and a
// reader that arrives between the last read of pg_locks and the LOCK TABLE
// are left to the attempt's lock_timeout, which still caps the stall
// behind the request.
func awaitSwapLocks(ctx context.Context, pool *pgxpool.Pool, built BuiltShadow, limit time.Duration, opts CutoverOptions) error {
	// INV: LK-2
	return executor.AwaitAccessExclusive(ctx, pool, built.Schema(), []string{built.SourceTable(), built.ShadowTable()},
		limit, opts.clock().Now, opts.sleep(), opts.holderReport)
}

// lingeringHolder reports whether err is a wait outside the lock queue that
// a reader or writer outlasted, so no lock was requested.
func lingeringHolder(err error) bool {
	_, ok := errors.AsType[*executor.LingeringHolderError](err)
	return ok
}

// awaitCutoverLocks is a live run's wait outside the lock queue before its
// cutover, run while the capture still applies the stream: the slot keeps
// confirming what the capture applied, and its lag ceiling still stops the
// run, for the whole wait. Ending the capture first would leave every
// change of the wait for the swap's drain to apply under ACCESS EXCLUSIVE.
// A holder that outlasts the window stops the run before its row says
// cutover, with nothing swapped and the slot kept for the next run.
func (r *Runner) awaitCutoverLocks(ctx context.Context, pool *pgxpool.Pool, built BuiltShadow) error {
	opts := r.cutoverOptions()
	if err := awaitSwapLocks(ctx, pool, built, opts.holderWaitWindow(), opts); err != nil {
		return fmt.Errorf("cutover of %s.%s: %w", built.Schema(), built.SourceTable(), err)
	}
	return nil
}

// cutoverOptions is the swap's options, with its waits outside the lock
// queue reported on the run's tracker.
func (r *Runner) cutoverOptions() CutoverOptions {
	return r.opts.Cutover.withHolderReport(r.opts.Tracker)
}

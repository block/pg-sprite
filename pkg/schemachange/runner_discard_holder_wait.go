package schemachange

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
)

// fenceRemoval takes the write fence off the target's source for a
// discard of what a stopped run left: removeFence for a restart, which
// requests its lock at once, and removeFenceOutsideQueue for
// Runner.Discard.
type fenceRemoval func(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable) error

// removeFence takes the write fence off the target's source under the
// shadow budgets, requesting ACCESS EXCLUSIVE at once.
func (r *Runner) removeFence(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable) error {
	return dropWriteFenceOf(ctx, pool, lock, target, r.opts.Shadow)
}

// removeFenceOutsideQueue is a discard's write fence removal: it first
// waits outside the lock queue, for at most the shadow budgets' lock
// timeout, while a reader or writer holds the source, then takes the fence
// off under that same lock timeout. DROP TRIGGER takes ACCESS EXCLUSIVE on
// the source, so a request made while a reader still holds the table would
// wait at the head of its lock queue, with every reader and writer
// arriving after it queued behind the request for as long as the lock
// timeout lasts. The wait is the one each cutover attempt makes
// (executor.AwaitAccessExclusive, for at most the attempt's lock timeout),
// timed by the cutover options' clock and sleep, and reported on the run's
// tracker when the host supplies one. A holder that outlasts it stops the
// discard with the *executor.LingeringHolderError naming the holder, whose
// code is the lock budget's, before the fence's lock is requested: the
// fence and the row stand, and a second discard finishes the job once the
// holder is gone. What the wait leaves to the lock timeout is the
// cutover's too: a holder of a stronger mode, and a reader that arrives
// between the wait's last read of pg_locks and the drop.
//
// The shadow drop does not wait. DROP TABLE on the shadow locks the shadow,
// its indexes, and its TOAST table, and nothing of the source's, its
// sequences included: the shape proof admits no foreign key, trigger, or
// dependent that would make the drop reach another relation. Only a
// session reading the shadow, which no application does, can hold it up,
// and only such sessions queue behind it. That holds while the shadow
// carries no constraint referencing another relation: a shadow that did
// would make the drop request ACCESS EXCLUSIVE on that relation at once,
// and the drop would need this wait too.
func (r *Runner) removeFenceOutsideQueue(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable) error {
	if err := requireTableLock(lock, target.Schema(), target.Table()); err != nil {
		return err
	}
	if err := r.awaitFenceLock(ctx, pool, lock, target); err != nil {
		return err
	}
	return r.removeFence(ctx, pool, lock, target)
}

// awaitFenceLock is removeFenceOutsideQueue's wait, bound to the table
// lock so a lost lock ends it.
func (r *Runner) awaitFenceLock(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable) error {
	ctx, stop := lock.Bind(ctx)
	defer stop()
	opts := r.cutoverOptions()
	// INV: LK-2 — the fence's ACCESS EXCLUSIVE is requested only once no
	// reader or writer holds the source, so the application never queues
	// behind a request waiting on a holder the wait outlasted.
	err := executor.AwaitAccessExclusive(ctx, pool, target.Schema(), []string{target.Table()},
		r.opts.Shadow.lockTimeout(), opts.clock().Now, opts.sleep(), opts.holderReport)
	if err != nil {
		return lockLossCause(lock, fmt.Errorf("take write fence off %s.%s: %w", target.Schema(), target.Table(), err))
	}
	return nil
}

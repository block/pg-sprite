package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// runUnderParentLock runs body under the advisory table lock of the
// partitioned table schema.table, held on a session dialed from cfg, and
// releases the lock once body returns. purpose names the run in the error of a
// lock that could not be taken. body is not run when the lock is not taken or
// is not held in the pool's database, and the error it returns is replaced by
// an invariant violation when the lock was lost while it ran.
func runUnderParentLock(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, schema, table, purpose string, body func(ctx context.Context) error) error {
	return runUnderParentLockThen(ctx, cfg, pool, schema, table, purpose, body, nil)
}

// stopCleanup is what a run does after body stopped with stopErr, before the
// table lock is released. callerCause is the cause the caller's context ended
// with, nil while the caller is still waiting. lock is the run's table lock,
// which may have been lost: a cleanup that changes the catalog first checks
// lock.Err and proves the lock held inside its own transaction
// (confirmLockInPoolDatabase), and changes nothing when it is not. Its result
// replaces stopErr.
type stopCleanup func(cleanupCtx context.Context, stopErr, callerCause error, lock *dbconn.TableLockSession) error

// runUnderParentLockThen is runUnderParentLock with a cleanup for a body that
// failed. When body returns an error, onStop runs on the context
// cleanupContext gives it: detached from the caller's cancellation, ended
// when the lock is lost, and capped once the run was stopped by its caller
// or from outside. A lost lock voids the exclusion a cleanup would rely on;
// the context then has already ended, and onStop is expected to change
// nothing and only name what it leaves. A nil onStop runs nothing.
func runUnderParentLockThen(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, schema, table, purpose string,
	body func(ctx context.Context) error, onStop stopCleanup) error {
	// INV: LK-1 — the parent's advisory lock excludes a second run on the same
	// parent for the whole build.
	lock, err := dbconn.AcquireTableLock(ctx, cfg, schema, table)
	if err != nil {
		return fmt.Errorf("lock %s for %s: %w", qualifiedName(schema, table), purpose, err)
	}
	// INV: LK-1 — an advisory lock excludes only inside its own database, and
	// the steps run on the pool, so the lock must be held in the pool's
	// database before any step runs.
	if err := confirmLockInPoolDatabase(ctx, pool, lock, schema, table); err != nil {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
		defer cancel()
		if releaseErr := lock.Release(releaseCtx); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release the table lock for %s: %w", qualifiedName(schema, table), releaseErr))
		}
		return err
	}
	// Everything the lock protects runs under a context that ends when the
	// lock is lost, so no statement outlives the exclusion it relied on.
	lockedCtx, stop := lock.Bind(ctx)
	err = body(lockedCtx)
	stop()
	if onStop != nil && err != nil {
		cause := callerCause(ctx)
		cleanupCtx, release := cleanupContext(ctx, lock, cappedFromStart(err, cause))
		err = onStop(cleanupCtx, err, cause, lock)
		release()
	}
	// INV: LK-1 — a lock lost while the build ran voids what it did under the
	// exclusion, whatever else it reported.
	if lost := lock.Err(); lost != nil {
		err = lockLostError(lost, err)
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	if releaseErr := lock.Release(releaseCtx); releaseErr != nil {
		err = errors.Join(err, fmt.Errorf("release the table lock for %s: %w", qualifiedName(schema, table), releaseErr))
	}
	return err
}

// callerCause is the cause the caller's ctx ended with, or nil while it has
// not ended.
func callerCause(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return context.Cause(ctx)
}

// cappedFromStart reports whether a cleanup after stopErr is capped from its
// start: the caller's context has ended (callerCause), or the run was
// cancelled from outside (ErrCancelledExternally), by Tracker.CancelBuild or
// an operator's pg_cancel_backend. Either way someone has asked the run to
// stop, and the cleanup must not keep it open past the cap.
func cappedFromStart(stopErr, callerCause error) bool {
	if callerCause != nil {
		return true
	}
	return errors.Is(stopErr, ErrCancelledExternally)
}

// errCleanupBudgetSpent ends a cleanup that ran sessionCleanupTimeout past a
// stop by the caller or from outside.
var errCleanupBudgetSpent = errors.New("the cleanup after the stop ran out of its budget")

// cleanupContext is the context a run's cleanup after a failed body runs on.
// The caller's ctx may have ended, or may end while the cleanup runs, and a
// cleanup cut short by it leaves the very indexes it exists to remove, so the
// context is detached from the caller's cancellation (context.WithoutCancel)
// and bound to the table lock instead, ending with it. It is capped at
// sessionCleanupTimeout. With capNow, the stop was the caller's or came from
// outside, and the cap counts from the cleanup's start. Otherwise it counts
// from the caller's stop, if the caller stops while the cleanup runs; a
// cleanup nobody stops keeps the bounds its own statements carry, as before.
// The cap is on the whole cleanup, however many statements it runs, and each
// statement's lock waits stay under the session's lock_timeout inside it.
//
// sessionCleanupTimeout is also the cap on a transaction's rollback after a
// stop, which every executor transaction takes through
// dbconn.RollbackBounded, and on the release of the lock's session, and it
// is longer than dbconn.DefaultLockTimeout, so under the default budgets
// one DROP INDEX can wait out its whole lock_timeout and still be
// reported. A cleanup
// therefore keeps a stopped run at most 2 × sessionCleanupTimeout longer than
// it took to stop before: the cap, then one detached step bounded by
// sessionCleanupTimeout for what the cap interrupted — the rollback of the
// transaction it ended, or, when it ended the data-fault unwind's concurrent
// drop of the failed partition's index, the stop of that drop's backend and
// the read-back of the index (settleFailedLeftover).
//
// The release function ends the context and waits for its watcher.
func cleanupContext(ctx context.Context, lock *dbconn.TableLockSession, capNow bool) (context.Context, func()) {
	detached, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	var watcher sync.WaitGroup
	watcher.Go(func() {
		if !capNow {
			select {
			case <-ctx.Done():
			case <-detached.Done():
				return
			}
		}
		// INV: LK-2 — a cleanup after a stop by the caller or from outside
		// is bounded by its own cap, in caller-owned mode too, where the
		// caller's context was the only bound.
		timer := time.NewTimer(sessionCleanupTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel(errCleanupBudgetSpent)
		case <-detached.Done():
		}
	})
	bound, unbind := lock.Bind(detached)
	return bound, func() {
		unbind()
		cancel(nil)
		watcher.Wait()
	}
}

// lockLostError is the error of a build whose table lock was lost. The step
// that was running when the lock went usually failed too, because the lost
// lock cancels its context, and its typed error (an invalid index its
// cancelled build left, an expired budget) would decide the outcome code
// ahead of the invariant violation. The step's error is therefore kept as
// text for the operator and not as a cause, so the code is always
// invariant-violation and errors.Is finds dbconn.ErrTableLockLost.
func lockLostError(lost, stepErr error) error {
	lockErr := fmt.Errorf("%w (LK-1): %w: %w", ErrInvariantViolation, dbconn.ErrTableLockLost, lost)
	if stepErr == nil {
		return lockErr
	}
	return fmt.Errorf("%w; the step that was running then failed: %s", lockErr, stepErr.Error())
}

// confirmLockInPoolDatabase proves, from a pool session, that the backend
// holding the build's table lock holds it in the database the pool is
// connected to. The lock is taken on a session dialed from cfg and every step
// runs on the pool, so a cfg and a pool that reach different databases would
// give the build no exclusion while both looked healthy. q is the pool, or a
// transaction on it: a cleanup that drops after a stop runs the same proof in
// its own transaction, so the lock is proven held by the lock's own session
// when the drop runs, not only at the last keepalive.
func confirmLockInPoolDatabase(ctx context.Context, q dbconn.AdvisoryLockHolder, lock *dbconn.TableLockSession, schema, table string) error {
	name := qualifiedName(schema, table)
	holder, found, err := dbconn.LookupTableLockHolder(ctx, q, schema, table)
	if err != nil {
		return fmt.Errorf("confirm the table lock for %s from the pool: %w", name, err)
	}
	if !found {
		return fmt.Errorf("%w: LK-1: no session holds the table lock for %s in the database the pool is connected to; the connection target and the pool must reach the same database",
			ErrInvariantViolation, name)
	}
	if holder.PID != lock.BackendPID() {
		return fmt.Errorf("%w: LK-1: backend %d holds the table lock for %s in the pool's database, not the build's lock session (backend %d); the connection target and the pool must reach the same database",
			ErrInvariantViolation, holder.PID, name, lock.BackendPID())
	}
	// A PID is unique only within one server, so the holder's backend start
	// must match too: the pair is what identifies the lock's own session.
	// pg_stat_activity hides another role's backend start, and without it
	// the pair cannot be compared, so the build refuses rather than assume.
	if holder.BackendStart.IsZero() {
		return fmt.Errorf("%w: the pool's role cannot read when the session holding the table lock for %s started, so it cannot tell that session from one on another server; connect the pool as the role the connection target uses, or grant the pool's role pg_read_all_stats",
			ErrTableLockUnconfirmed, name)
	}
	if !holder.BackendStart.Equal(lock.BackendStart()) {
		return fmt.Errorf("%w: LK-1: backend %d in the pool's database holds the table lock for %s but started at %s, and the build's lock session started at %s; the connection target and the pool must reach the same server",
			ErrInvariantViolation, holder.PID, name, holder.BackendStart.Format(time.RFC3339Nano), lock.BackendStart().Format(time.RFC3339Nano))
	}
	return nil
}

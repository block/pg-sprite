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

// stopCleanup is what a run does, still under the table lock, after body
// stopped with stopErr. callerCause is the cause the caller's context ended
// with, nil while the caller is still waiting. Its result replaces stopErr.
type stopCleanup func(cleanupCtx context.Context, stopErr, callerCause error) error

// runUnderParentLockThen is runUnderParentLock with a cleanup for a body that
// failed. When body returns an error and the lock is still held, onStop runs
// under the lock on the context cleanupContext gives it: detached from the
// caller's cancellation, ended when the lock is lost, and capped once the
// caller has stopped. A lost lock voids the exclusion the cleanup would rely
// on, so onStop never runs then. A nil onStop runs nothing.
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
	if onStop != nil && err != nil && lock.Err() == nil {
		cleanupCtx, release := cleanupContext(ctx, lock)
		err = onStop(cleanupCtx, err, callerCause(ctx))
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

// errCleanupBudgetSpent ends a cleanup that ran sessionCleanupTimeout past the
// caller's stop.
var errCleanupBudgetSpent = errors.New("the cleanup after the caller's stop ran out of its budget")

// cleanupContext is the context a run's cleanup after a failed body runs on.
// The caller's ctx may have ended, or may end while the cleanup runs, and a
// cleanup cut short by it leaves the very indexes it exists to remove, so the
// context is detached from the caller's cancellation (context.WithoutCancel)
// and bound to the table lock instead, ending with it. It is capped at
// sessionCleanupTimeout, counted from the later of the caller's stop and the
// cleanup's start: a cleanup that starts after the caller stopped gets the
// whole cap, and one the caller stops midway gets the cap from then on. A
// cleanup the caller never stops keeps the bounds its own statements carry,
// as before. The cap is on the whole cleanup, however many statements it
// runs, and each statement's lock waits stay under the session's
// lock_timeout inside it.
//
// sessionCleanupTimeout is the budget every other cleanup after a stop
// already takes (a step's rollback, the lock's release), and it is longer
// than dbconn.DefaultLockTimeout, so under the default budgets one DROP INDEX
// can wait out its whole lock_timeout and still be reported. A cleanup
// therefore keeps a stopped run at most 2 × sessionCleanupTimeout longer than
// it took to stop before: the cap, then one detached step bounded by
// sessionCleanupTimeout for what the cap interrupted — the rollback of the
// transaction it ended, or, when it ended the data-fault unwind's concurrent
// drop of the failed partition's index, the stop of that drop's backend and
// the read-back of the index (settleFailedLeftover).
//
// The release function ends the context and waits for its watcher.
func cleanupContext(ctx context.Context, lock *dbconn.TableLockSession) (context.Context, func()) {
	detached, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	var watcher sync.WaitGroup
	watcher.Go(func() {
		select {
		case <-ctx.Done():
		case <-detached.Done():
			return
		}
		// INV: LK-2 — a cleanup after the caller's stop is bounded by its
		// own cap, in caller-owned mode too, where the caller's context was
		// the only bound.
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
// give the build no exclusion while both looked healthy.
func confirmLockInPoolDatabase(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, schema, table string) error {
	name := qualifiedName(schema, table)
	holder, found, err := dbconn.LookupTableLockHolder(ctx, pool, schema, table)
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

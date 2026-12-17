package migrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// DefaultRunLockWait is how long the CLI waits for a run lock other
// sessions hold before it refuses the run. A library caller sets
// RunLock.Wait itself; its zero value makes one attempt.
const DefaultRunLockWait = time.Minute

// RunLock asks a run to hold a caller-named advisory lock exclusively for
// its whole length, on a dedicated session of pg-sprite's own: the way an
// application that serializes its schema changes on one bigint key, holding
// it exclusively to change the schema and shared for work that must not
// meet a schema change, hands that key to pg-sprite instead of holding it
// on a connection of its own, whose loss would let the run go on
// unprotected.
//
// The key is taken with the single-bigint advisory lock functions, the
// form pg_advisory_lock(bigint) and pg_advisory_lock_shared(bigint) use;
// the two-argument form pg-sprite's table locks use is a separate key space
// and never conflicts with it. The run waits for a held key by retrying,
// never by blocking in pg_advisory_lock, whose waiting backend would hold a
// snapshot that a concurrent index build in the same database waits out.
type RunLock struct {
	// Key is the advisory lock key, as the application names it.
	Key int64
	// Wait is how long the run keeps retrying a key other sessions hold,
	// exclusively or shared, before it refuses with reason run-lock-held
	// and plans and executes nothing. Zero makes one attempt; negative is
	// rejected.
	Wait time.Duration
	// Keepalive is how often the lock session confirms it still holds the
	// key; a lost key is noticed within two intervals. Zero takes the table
	// lock's default; negative is rejected. It must stay under any
	// idle_session_timeout the server or a pooler in front of it enforces.
	Keepalive time.Duration
}

// validateRunLock rejects an unrunnable run lock policy before any database
// work.
func (o Options) validateRunLock() error {
	if o.RunLock == nil {
		return nil
	}
	if o.RunLock.Wait < 0 {
		return fmt.Errorf("migrate: Options.RunLock.Wait must not be negative, got %s", o.RunLock.Wait)
	}
	if o.RunLock.Keepalive < 0 {
		return fmt.Errorf("migrate: Options.RunLock.Keepalive must not be negative, got %s", o.RunLock.Keepalive)
	}
	if o.Connection.URL == "" {
		return fmt.Errorf("migrate: Options.RunLock is held on a session opened from Options.Connection, which is unset: %w", ErrConnectionRequired)
	}
	return nil
}

// runLockHeldRefusal: other sessions held the caller-named run lock for the
// whole wait. It clears when they let go, so the class is environmental.
func runLockHeldRefusal() verdict.Refusal {
	return verdict.Environmental(verdict.ReasonRunLockHeld)
}

// holdRunLock runs body under Options.RunLock when it is set, and runs it
// as it is otherwise. The lock is taken before body plans anything, and
// held, confirmed from the pool, until body returns:
//
//   - a key other sessions hold for the whole wait returns refuse's result
//     and a nil error, with body never run;
//   - body runs under a context the lock session cancels when it loses the
//     key, and is handed the session, so each step confirms it before it
//     runs (confirmRunLock); without Options.RunLock it is handed nil;
//   - a key lost while body ran, or not shown held when it is released,
//     returns lost's result together with an error matching
//     dbconn.ErrRunLockLost and dbconn.ErrInvariantViolation (LK-6).
func holdRunLock[R any](ctx context.Context, pool *pgxpool.Pool, opts Options,
	refuse func(*dbconn.RunLockHeldError) R, lost func(R, error) R,
	body func(context.Context, *dbconn.RunLockSession) (R, error)) (R, error) {
	if opts.RunLock == nil {
		return body(ctx, nil)
	}
	var zero R
	if err := opts.validate(); err != nil {
		return zero, err
	}
	session, err := dbconn.AcquireRunLock(ctx, opts.Connection, opts.RunLock.Key,
		dbconn.RunLockOptions{Wait: opts.RunLock.Wait, Keepalive: opts.RunLock.Keepalive, Logger: opts.audit()})
	if heldErr, ok := errors.AsType[*dbconn.RunLockHeldError](err); ok {
		// The key is held: nothing was taken, whatever closing the
		// attempt's session reported beside it. A holder read that failed
		// is named in the refusal's detail.
		return refuse(heldErr), nil
	}
	if err != nil {
		return zero, err
	}
	// INV: LK-6 — the pool's own read of pg_locks must show the key granted
	// to the lock session before anything is planned: it proves the session
	// reached the pool's database, where alone the key excludes anything.
	if err := session.Confirm(ctx, pool); err != nil {
		confirmErr := firstConfirmError(session, err)
		return zero, errors.Join(confirmErr, releaseRunLock(ctx, session, opts))
	}
	opts.logger().Debug("run lock acquired", "key", opts.RunLock.Key, "backend_pid", session.BackendPID())

	lockCtx, stop := session.Bind(ctx)
	result, runErr := body(lockCtx, session)
	stop()
	lostErr := session.Err()
	releaseErr := releaseRunLock(ctx, session, opts)
	if lostErr == nil && releaseErr != nil {
		lostErr = releaseErr
	}
	if lostErr == nil {
		return result, runErr
	}
	// INV: LK-6 — a run whose key was lost, or cannot be shown held at its
	// end, does not report success: steps may have run unprotected.
	if !errors.Is(lostErr, dbconn.ErrRunLockLost) {
		lostErr = fmt.Errorf("%w (LK-6): %w: %w", dbconn.ErrInvariantViolation, dbconn.ErrRunLockLost, lostErr)
	}
	if runErr != nil {
		return lost(result, lostErr), fmt.Errorf("%w; the run stopped: %w", lostErr, runErr)
	}
	return lost(result, lostErr), lostErr
}

// firstConfirmError names why the pool could not confirm the run lock
// before the run planned anything, err being Confirm's error. A key the
// session lost already is that loss. A key the pool sees with no holder, or
// another, means Options.Connection reached another database or server
// than the pool: a wiring mistake, not a lost lock, so it does not carry
// ErrRunLockLost. Any other error, such as a lookup that timed out or a
// role that cannot read the session's start, is returned as it is.
func firstConfirmError(session *dbconn.RunLockSession, err error) error {
	name := dbconn.RunLockName(session.Key())
	switch {
	case session.Err() != nil:
		return err
	case errors.Is(err, dbconn.ErrRunLockLost):
		return fmt.Errorf("%w (LK-6): the run lock session does not hold %s as the pool sees it; "+
			"Options.Connection must reach the server and database the pool was dialed with: %v",
			dbconn.ErrInvariantViolation, name, err)
	default:
		return fmt.Errorf("confirm %s from the pool before the run: %w", name, err)
	}
}

// releaseRunLock releases the run lock session under a bound of its own,
// since the run's context may already have ended. A release whose unlock
// succeeded but whose close failed held the key to the end, so it is
// logged and not returned: it is no lost lock.
func releaseRunLock(ctx context.Context, session *dbconn.RunLockSession, opts Options) error {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout)
	defer cancel()
	err := session.Release(releaseCtx)
	if errors.Is(err, dbconn.ErrCloseAfterRelease) {
		opts.logger().Warn("run lock released, but its session did not close cleanly",
			"key", session.Key(), "backend_pid", session.BackendPID(), "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("release %s: %w", dbconn.RunLockName(session.Key()), err)
	}
	return nil
}

// confirmRunLock is the run lock's guard before a step: when the run holds
// one, the pool must still see it granted to lock's session. It is nil when
// lock is nil, the run holding none.
func confirmRunLock(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.RunLockSession) error {
	if lock == nil {
		return nil
	}
	return lock.Confirm(ctx, pool)
}

// runLockHolders converts the holders a refusal read to the verdict's form.
func runLockHolders(e *dbconn.RunLockHeldError) []verdict.RunLockHolder {
	holders := make([]verdict.RunLockHolder, 0, len(e.Holders))
	for _, h := range e.Holders {
		holders = append(holders, verdict.RunLockHolder{PID: h.PID, ApplicationName: h.ApplicationName, Mode: runLockMode(h.Mode)})
	}
	return holders
}

// runLockMode maps the pg_locks mode of an advisory lock to the verdict's
// token. An advisory lock is held in no other mode, so any other value is
// carried as pg_locks reported it rather than guessed at.
func runLockMode(mode dbconn.RunLockMode) verdict.RunLockMode {
	switch mode {
	case dbconn.RunLockModeExclusive:
		return verdict.RunLockModeExclusive
	case dbconn.RunLockModeShared:
		return verdict.RunLockModeShared
	default:
		return verdict.RunLockMode(mode)
	}
}

// runLockHeldDetail explains a run-lock-held refusal.
func runLockHeldDetail(e *dbconn.RunLockHeldError) string {
	return e.Error() + "; nothing was planned or executed — run again once the holders let go, or wait longer for them"
}

// runLockHeldVerdict is the refusal, in verdict form, of a change whose
// run lock other sessions held for the whole wait: a statement, sql, on
// table, or a row security change on table, with sql empty.
func runLockHeldVerdict(sql, table string, e *dbconn.RunLockHeldError) verdict.Verdict {
	v := verdict.Verdict{Statement: sql, Table: table, Detail: runLockHeldDetail(e)}.WithRefusal(runLockHeldRefusal())
	v.RunLockHolders = runLockHolders(e)
	return v
}

// runLockLostVerdict marks a verdict whose run lost its run lock. A
// statement that executed, or failed partway, ends failed with the code the
// loss maps to, invariant-violation; a refusal, which ran nothing, and the
// zero verdict of a run stopped before its verdict, stand as they are.
func runLockLostVerdict(v verdict.Verdict, lostErr error) verdict.Verdict {
	if v.Outcome == "" || v.Outcome == verdict.OutcomeRefused {
		return v
	}
	v.Outcome = verdict.OutcomeFailed
	v.Code = string(executor.OutcomeCode(lostErr))
	v.Detail = runLockLostDetail(lostErr, v.Detail)
	return v
}

// runLockHeldResult is the desired-state refusal of a run whose run lock
// other sessions held for the whole wait.
func runLockHeldResult(e *dbconn.RunLockHeldError) DesiredResult {
	r := DesiredResult{}.refused(runLockHeldRefusal(), runLockHeldDetail(e))
	r.RunLockHolders = runLockHolders(e)
	return r
}

// runLockLost marks a desired-state result whose run lost its run lock: an
// executed outcome ends failed, and the detail says the lock was lost
// before what the run had reached. A refusal, a failure, and the zero
// result keep their outcome.
func (r DesiredResult) runLockLost(lostErr error) DesiredResult {
	if r.Outcome == "" {
		return r
	}
	if executedOutcome(r.Outcome) {
		r.Outcome = verdict.OutcomeFailed
	}
	r.Detail = runLockLostDetail(lostErr, r.Detail)
	return r
}

// runLockLostDetail prefixes detail with the loss of the run lock.
func runLockLostDetail(lostErr error, detail string) string {
	return fmt.Sprintf("the run lock was lost while the run held it, so the run did not finish under it (%v); %s", lostErr, detail)
}

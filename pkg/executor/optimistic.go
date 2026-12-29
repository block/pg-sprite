// Package executor runs schema changes against the database. It holds the
// optimistic front door — attempt the change directly under a tight
// lock_timeout and statement_timeout so it can only succeed if it is
// effectively an instant / in-place change; a budget overrun cancels the
// statement cleanly, nothing is executed, and a typed BudgetError surfaces
// for the caller to turn into a not-native-safe verdict — and the native
// executors for the classified safe idioms, starting with the concurrent
// index build (BuildIndexConcurrently). The files of the concurrent index
// creation path — the build, its budget, its typed refusals, the backend
// inspection, and the invalid-index outcome — carry the cic_ prefix.
//
// This is a safety-critical core package: see SAFETY.md. It never trusts the
// caller's classification — its own protections are the budget, applied with
// SET LOCAL inside the attempt's transaction regardless of session defaults,
// and the statement binding: it accepts only a parsed statement.Statement
// (exactly one statement by construction) whose target matches the
// preflighted table (invariant ST-7).
package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrInvariantViolation aliases dbconn's fail-closed error class for breaches
// of the registry in docs/invariants.md. It is never a warning and never retried.
var ErrInvariantViolation = dbconn.ErrInvariantViolation

// SQLSTATE codes the attempt maps to budget outcomes. Postgres errors are
// matched by SQLSTATE, never by message text.
const (
	sqlstateLockNotAvailable = "55P03" // lock_timeout expired
	sqlstateQueryCanceled    = "57014" // statement_timeout expired
)

// BudgetCause says which budget the optimistic attempt exceeded.
type BudgetCause int

// The two budgets an attempt runs under.
const (
	// CauseLock means the lock was not granted within lock_timeout: the
	// table is too contended for a blind attempt right now.
	CauseLock BudgetCause = iota + 1
	// CauseStatement means the statement ran past statement_timeout: the
	// change is doing real work (a rewrite), not an in-place catalog change.
	CauseStatement
)

// String returns the human-readable budget name.
func (c BudgetCause) String() string {
	switch c {
	case CauseLock:
		return "lock budget"
	case CauseStatement:
		return "statement budget"
	default:
		return "unknown budget"
	}
}

// BudgetError reports that an execution attempt exceeded one of its budgets
// and was cancelled cleanly by the server: the statement did not take
// effect. It is a refusal input, not an operational failure.
type BudgetError struct {
	// Cause is the budget that was exceeded.
	Cause BudgetCause
	// Budget is the configured limit for that cause.
	Budget time.Duration
	// Attempts is the number of bounded transactions tried. It is greater
	// than one when lock acquisition retries were exhausted.
	Attempts int
	// cause is the server's own error, kept reachable through Unwrap so
	// triage can read the SQLSTATE and message the budget verdict stands on.
	cause error
}

// Error implements the error interface.
func (e *BudgetError) Error() string {
	if e.Attempts > 1 {
		return fmt.Sprintf("execution exceeded its %s (%s) after %d bounded attempts", e.Cause, e.Budget, e.Attempts)
	}
	return fmt.Sprintf("execution exceeded its %s (%s) and was cancelled", e.Cause, e.Budget)
}

// Unwrap exposes the server error behind the budget verdict.
func (e *BudgetError) Unwrap() error { return e.cause }

// NewBudgetError builds the BudgetError a step outside this package
// returns when a budget ran out, with the server's error behind the
// verdict reachable through Unwrap, as the steps in this package build it.
func NewBudgetError(c BudgetCause, budget time.Duration, attempts int, cause error) *BudgetError {
	return &BudgetError{Cause: c, Budget: budget, Attempts: attempts, cause: cause}
}

// RetryPolicy bounds retries after lock_timeout expires. Backoff doubles
// after each failed attempt and is capped at MaxBackoff.
type RetryPolicy struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	// HolderWait is the longest a step waits outside the lock queue,
	// before its first attempt requests its lock, while a transaction
	// that has held a lock reads or writes take, on a table the step
	// locks, keeps holding it. An attempt that queued behind such a
	// transaction would hold back every later reader and writer of the
	// table for its whole lock budget. Once the holder finishes, the
	// attempts run as they would without the wait. A holder still there
	// when the wait runs out ends the step with a *LingeringHolderError
	// before any attempt, so no reader or writer queues behind it; the
	// step runs again unchanged once no transaction holds a conflicting
	// lock on the table. Native and sequence steps,
	// table drops, and create steps that declare a foreign key wait. An
	// index rename, a concurrent partition detach, and an enum value add
	// take no lock a reader or writer conflicts with, so they never wait.
	// Zero requests the lock at once.
	HolderWait time.Duration
}

// DefaultRetryPolicy returns the safe native-DDL retry policy used by
// callers that do not need to tune lock acquisition.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     time.Second,
		HolderWait:     DefaultHolderWait,
	}
}

func (p RetryPolicy) validate() error {
	if p.MaxAttempts < 1 {
		return fmt.Errorf("retry attempts must be at least 1, got %d", p.MaxAttempts)
	}
	if p.InitialBackoff < 0 {
		return fmt.Errorf("initial retry backoff must not be negative, got %s", p.InitialBackoff)
	}
	// Zero backoff with retries enabled would re-enter the lock queue
	// back-to-back, each occupancy blocking queued traffic for the full
	// lock budget with no pause for the blocker to drain.
	if p.MaxAttempts > 1 && p.InitialBackoff == 0 {
		return fmt.Errorf("initial retry backoff must be positive when retries are enabled, got %d attempts with no backoff", p.MaxAttempts)
	}
	if p.MaxBackoff < p.InitialBackoff {
		return fmt.Errorf("maximum retry backoff %s must be at least initial backoff %s", p.MaxBackoff, p.InitialBackoff)
	}
	if p.HolderWait < 0 || p.HolderWait > maxOverallBudget {
		return fmt.Errorf("lock holder wait must be between 0 and %s, got %s", maxOverallBudget, p.HolderWait)
	}
	return nil
}

// Budget bounds one optimistic attempt. Both limits must be at least
// minBudget: an unbounded attempt is exactly the stall the front door exists
// to prevent.
type Budget struct {
	// LockTimeout bounds how long the attempt may wait in the lock queue.
	LockTimeout time.Duration
	// StatementTimeout bounds how long the statement may run once started.
	StatementTimeout time.Duration
}

// minBudget is the smallest expressible budget: budgets are applied to
// PostgreSQL in whole milliseconds, and a sub-millisecond value would
// truncate to 0 — which disables the corresponding limit entirely.
const minBudget = time.Millisecond

// validate rejects budgets that would leave the attempt unbounded. Rejecting
// a sub-millisecond budget is more fail-closed than silently rounding it up.
func (b Budget) validate() error {
	// INV: LK-2 — the attempt is bounded by construction; a zero, negative,
	// or sub-millisecond timeout would disable the corresponding PostgreSQL
	// limit after millisecond truncation.
	if b.LockTimeout < minBudget {
		return fmt.Errorf("lock budget must be at least %s, got %s", minBudget, b.LockTimeout)
	}
	if b.StatementTimeout < minBudget {
		return fmt.Errorf("statement budget must be at least %s, got %s", minBudget, b.StatementTimeout)
	}
	// Both settings are int32-millisecond server GUCs sent raw via
	// SET LOCAL: a value beyond the server ceiling would be rejected
	// mid-attempt as an out-of-range setting — an operational error where
	// a budget defect decidable here should refuse at admission.
	if b.LockTimeout > maxOverallBudget {
		return fmt.Errorf("lock budget must be at most %s, got %s", maxOverallBudget, b.LockTimeout)
	}
	if b.StatementTimeout > maxOverallBudget {
		return fmt.Errorf("statement budget must be at most %s, got %s", maxOverallBudget, b.StatementTimeout)
	}
	return nil
}

// ExecuteNative runs transactional native DDL under transaction-local
// budgets and retries only lock_timeout failures, bounded by retry. The
// table must have passed preflight and the statement must target it — both
// proofs make the unsafe call unrepresentable: a statement.Statement can
// only come from ParseOne (exactly one statement, parsed by the real
// grammar), and a target mismatch is refused before anything executes, so a
// proof for one table cannot smuggle SQL against another. Each attempt is a
// new transaction, so neither an aborted transaction nor its settings can
// leak through the pool. When the proof carries a schema, each attempt runs
// with search_path pinned to that schema then public, so the statement's
// unqualified secondary names resolve in the target schema — the same
// resolution the create path and the introspection read path use. On
// success the change is committed: it was effectively instant. If the lock
// budget is exhausted across all bounded attempts, a *BudgetError carrying
// the attempt count is returned.
// Statement timeouts and all other failures return immediately: repeating
// work that exceeded its execution budget is not a lock-acquisition
// strategy.
func ExecuteNative(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy) error {
	return executeNative(ctx, pool, pt, st, b, retry, nil, nil, nil, nil)
}

// ExecuteNativeWithProgress runs an optimistic native attempt while updating
// tracker. The caller may poll tracker concurrently with this blocking call.
func ExecuteNativeWithProgress(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy, tracker *progress.Tracker) error {
	return executeNativeWithProgress(ctx, pool, pt, st, b, retry, nil, nil, progress.OperationOptimistic, tracker)
}

// ExecuteNativeAdoptingWithProgress is ExecuteNativeWithProgress for a
// planned ADD CONSTRAINT ... USING INDEX (schemadiff.Change.Adopts): each
// attempt first checks, under the table's lock and in the same
// transaction, that adopts.Index is still valid and still has adopts.Def,
// and refuses with ErrAdoptedIndexDrift when it is not — the check
// RunSequenceAdopting runs on its adopting step. A statement that does not
// take over adopts.Index is refused as an invariant violation before
// anything runs.
func ExecuteNativeAdoptingWithProgress(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy, adopts schemadiff.IndexAdoption, tracker *progress.Tracker) error {
	return executeNativeWithProgress(ctx, pool, pt, st, b, retry, &adopts, nil, progress.OperationOptimistic, tracker)
}

// ExecuteNativeValidatingWithProgress is ExecuteNativeWithProgress for a
// planned VALIDATE CONSTRAINT (schemadiff.Change.Validates): each attempt
// first checks, under the validation's own SHARE UPDATE EXCLUSIVE lock and
// in the same transaction, that validates.Constraint still has
// validates.Def, and refuses with ErrValidatedConstraintDrift when it does
// not — the check RunSequenceValidating runs on its validating step. A
// statement that does not validate validates.Constraint is refused as an
// invariant violation before anything runs. The validation scan is bounded
// by b.StatementTimeout, so size it as a sequence sizes
// ValidateBudget.Overall; the tracker reports the step as a
// constraint-validation scan, as the sequence executor does.
func ExecuteNativeValidatingWithProgress(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy, validates schemadiff.ConstraintValidation, tracker *progress.Tracker) error {
	return executeNativeWithProgress(ctx, pool, pt, st, b, retry, nil, &validates, progress.OperationValidate, tracker)
}

// executeNativeWithProgress is executeNative as one tracked step reported
// under operation; a nil tracker is a caller bug refused before anything
// runs.
func executeNativeWithProgress(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, operation progress.Operation, tracker *progress.Tracker) (err error) {
	if tracker == nil {
		return fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	tracker.Start(1, operation)
	tracker.StartStep(1, operation, st.SQL())
	defer func() { tracker.Finish(err) }()
	return executeNative(ctx, pool, pt, st, b, retry, adopts, validates, nil, tracker)
}

// executeNative runs st as bounded native attempts. When adopts is set, st
// is the ADD CONSTRAINT ... USING INDEX that takes over that index, and
// each attempt checks the index against the planned definition under the
// table's lock before attaching it. When validates is set, st is the
// VALIDATE CONSTRAINT of that constraint, checked the same way. When
// dropped is set, st is the ALTER TABLE that drops that column, constraint,
// or NOT NULL, and each attempt checks its definition against the plan's
// under the table's lock before dropping it.
func executeNative(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, b Budget, retry RetryPolicy, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject, tracker *progress.Tracker) error {
	if err := b.validate(); err != nil {
		return err
	}
	if err := retry.validate(); err != nil {
		return err
	}
	// An ALTER INDEX ... RENAME TO names an index, not a table, so its
	// ST-7 binding is checked in the catalog, under the table's lock, by
	// the index-rename path rather than on the statement's text.
	if st.Kind() == statement.KindRenameIndex {
		if adopts != nil || validates != nil || dropped != nil {
			return fmt.Errorf("%w: an index rename carries no adoption, validation, or drop check", ErrInvariantViolation)
		}
		return executeIndexRename(ctx, pool, pt, st, b, retry, nil, tracker)
	}
	// INV: ST-7 — the executor runs exactly the statement that was gated,
	// and only against the table the preflight proof verified.
	if st.Table() == "" || st.Schema() != pt.Schema() || st.Table() != pt.Table() {
		return fmt.Errorf("%w: ST-7: statement targets %q but preflight verified %q",
			ErrInvariantViolation, qualifiedName(st.Schema(), st.Table()), qualifiedName(pt.Schema(), pt.Table()))
	}
	// The attempt runs with search_path pinned to the proof's schema (when
	// the proof carries one — an unqualified lookup carries none and runs
	// under the session default), so the statement's unqualified secondary
	// names — a column's type, an expression's function — resolve in the
	// target schema whether the run creates the table or alters it.
	// A native drop is checked against the replica identity, a column drop
	// against the publications that name the column, an index
	// adoption against the planned index definition, and a validation
	// against the planned constraint definition, again inside the
	// attempt's own transaction, under the lock it runs with: the plan's
	// facts were read before the transaction began.
	drops, err := replicaIdentityDrops(st)
	if err != nil {
		return err
	}
	var checks []func(context.Context, pgx.Tx) error
	if len(drops) > 0 {
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refuseReplicaIdentityLoss(ctx, tx, st, drops)
		})
	}
	if columns := droppedColumns(drops); len(columns) > 0 {
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refusePublishedColumnDrops(ctx, tx, st, columns)
		})
	}
	if adopts != nil {
		ok, err := adoptsIndex(st, adopts.Index)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %q was planned to take over index %s but does not",
				ErrInvariantViolation, st.SQL(), adopts.Index)
		}
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refuseAdoptedIndexDrift(ctx, tx, st, *adopts)
		})
	}
	if validates != nil {
		ok, err := validatesConstraint(st, validates.Constraint)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %q was planned to validate constraint %s but does not",
				ErrInvariantViolation, st.SQL(), validates.Constraint)
		}
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refuseValidatedConstraintDrift(ctx, tx, st, *validates)
		})
	}
	if dropped != nil {
		ok, err := dropsObject(st, dropped)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %q was planned to drop %s %s but does not",
				ErrInvariantViolation, st.SQL(), dropped.Kind, dropped.Name)
		}
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refuseDroppedObjectDrift(ctx, tx, st, *dropped)
		})
	}
	swaps, err := timeZoneSwapCandidates(st)
	if err != nil {
		return err
	}
	if len(swaps) > 0 {
		checks = append(checks, func(ctx context.Context, tx pgx.Tx) error {
			return refuseTimeZoneSwapOutsideUTC(ctx, tx, st, swaps)
		})
	}
	var before func(context.Context, pgx.Tx) error
	if len(checks) > 0 {
		before = func(ctx context.Context, tx pgx.Tx) error {
			for _, check := range checks {
				if err := check(ctx, tx); err != nil {
					return err
				}
			}
			return nil
		}
	}
	tables, err := nativeLockedTables(st, pt.Schema(), pt.Table())
	if err != nil {
		return err
	}
	tables, err = withDroppedForeignKeyTables(ctx, pool, st, pt.Schema(), pt.Table(), tables)
	if err != nil {
		return err
	}
	// INV: LK-2 — the step requests its lock once no long-lived reader or
	// writer holds one on a table it locks, so it never sits at the head of
	// the lock queue behind one, and ends without requesting it when one is
	// still there after HolderWait.
	if err := awaitLockQueue(ctx, pool, tables, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return err
	}
	return executeWithLockRetryObserved(ctx, retry, func(ctx context.Context) error {
		return executeBoundedAttemptAs(ctx, pool, st, b, AttemptSearchPath(pt.Schema(), nil), "", before, nil)
	}, sleepContext, func(attempt int) {
		if tracker != nil {
			tracker.SetAttempt(attempt)
		}
	})
}

// AttemptSearchPath is the search_path an attempt on a table in schema runs
// under: the schema, then public, where extension types live, then each
// extension schema the desired file resolves names against that the path
// does not already list (see statement.DesiredSchema.WithExtensionSchemas).
func AttemptSearchPath(schema string, extensions []string) []string {
	return dbconn.WithExtensionSchemas([]string{schema, "public"}, extensions)
}

// txBeginner begins a transaction: *pgxpool.Pool on one of its connections,
// *pgx.Conn on itself.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// executeBoundedAttemptAs is the shared transactional attempt behind the
// optimistic and create paths. When searchPath is set, the transaction's
// search_path is pinned to it (see AttemptSearchPath) — the same policy
// the diff resolved names under — so a statement's unqualified references
// (a column's type, an expression's function) resolve exactly as the diff
// resolved them, never via the session's ambient search_path.
//
// It runs as role when one is set, and runs before, when set, inside the
// attempt's transaction under its budgets and ahead of the statement. An
// error from before ends the attempt with nothing submitted; a lock it waits on past lock_timeout is a lock budget
// failure like the statement's own. It runs after, when set, in the same
// transaction once the statement has run and before the commit, so an
// error from after rolls the statement back. The transaction runs on
// session, a pool or a connection of its own.
func executeBoundedAttemptAs(ctx context.Context, session txBeginner, st statement.Statement, b Budget, searchPath []string, role string, before, after func(context.Context, pgx.Tx) error) error {
	tx, err := session.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin optimistic attempt: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path a rollback error
		// only means the connection died, and the server aborts the
		// transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller,
		// and any lock the attempt took on a live session, past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()

	// INV: LK-2 — budgets are applied inside this transaction regardless of
	// the session defaults, so the attempt cannot outlive them even on a
	// misconfigured pool. A bare integer is milliseconds to PostgreSQL;
	// SET LOCAL cannot use bind parameters. The transaction-local
	// search_path is built by dbconn so it upholds CO-9 like the session's.
	setBudgets := "SET LOCAL lock_timeout = " + strconv.FormatInt(b.LockTimeout.Milliseconds(), 10) +
		"; SET LOCAL statement_timeout = " + strconv.FormatInt(b.StatementTimeout.Milliseconds(), 10)
	if len(searchPath) > 0 {
		setBudgets += "; " + dbconn.LocalSearchPath(searchPath...)
	}
	if _, err := tx.Exec(ctx, setBudgets); err != nil {
		return fmt.Errorf("set attempt budgets: %w", err)
	}
	// INV: LK-2 — a commit that would wait for a missing synchronous
	// standby is refused before the lock: no server timeout ends the commit's
	// wait, a cancel ends it only once the commit already stands, and the
	// lock would block the table's reads meanwhile.
	if err := RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return err
	}
	if role != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+pgx.Identifier{role}.Sanitize()); err != nil {
			return fmt.Errorf("set create owner role %s: %w", role, err)
		}
	}

	if before != nil {
		if err := before(ctx, tx); err != nil {
			if budgetErr := asBudgetError(err, b); budgetErr != nil {
				return budgetErr
			}
			return err
		}
	}
	if _, err := tx.Exec(ctx, st.SQL()); err != nil {
		if budgetErr := asBudgetError(err, b); budgetErr != nil {
			return budgetErr
		}
		return fmt.Errorf("optimistic attempt: %w", err)
	}
	if after != nil {
		if err := after(ctx, tx); err != nil {
			if budgetErr := asBudgetError(err, b); budgetErr != nil {
				return budgetErr
			}
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		// INV: LK-4 — a COMMIT that did not return success may still have
		// landed (a dropped connection, a failover, the caller's context
		// ending mid-commit), so the attempt is never reported as rolled
		// back: the outcome is typed unknown and left to catalog inspection.
		return &CommitOutcomeUnknownError{Err: fmt.Errorf("commit optimistic attempt: %w", err)}
	}
	return nil
}

type sleepFunc func(context.Context, time.Duration) error

func executeWithLockRetry(ctx context.Context, policy RetryPolicy, attempt func(context.Context) error, sleep sleepFunc) error {
	return executeWithLockRetryObserved(ctx, policy, attempt, sleep, func(int) {})
}

func executeWithLockRetryObserved(ctx context.Context, policy RetryPolicy, attempt func(context.Context) error, sleep sleepFunc, observe func(int)) error {
	for i := 1; i <= policy.MaxAttempts; i++ {
		observe(i)
		err := attempt(ctx)
		if err == nil {
			return nil
		}
		var budgetErr *BudgetError
		if !errors.As(err, &budgetErr) || budgetErr.Cause != CauseLock {
			return err
		}
		if i == policy.MaxAttempts {
			budgetErr.Attempts = i
			return budgetErr
		}
		if err := sleep(ctx, retryBackoff(policy, i)); err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: LK-2: retry loop escaped its bounded attempts", ErrInvariantViolation)
}

func retryBackoff(policy RetryPolicy, failedAttempts int) time.Duration {
	delay := policy.InitialBackoff
	for i := 1; i < failedAttempts && delay < policy.MaxBackoff; i++ {
		if delay > policy.MaxBackoff/2 {
			return policy.MaxBackoff
		}
		delay *= 2
	}
	if delay > policy.MaxBackoff {
		return policy.MaxBackoff
	}
	return delay
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// qualifiedName renders schema.table for error messages, omitting the dot
// when the name is unqualified.
func qualifiedName(schema, table string) string {
	if schema == "" {
		return table
	}
	return schema + "." + table
}

// asBudgetError maps a PostgreSQL error to the budget it exceeded, or nil
// when the error is not a budget overrun.
func asBudgetError(err error, b Budget) *BudgetError {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil
	}
	switch pgErr.Code {
	case sqlstateLockNotAvailable:
		return &BudgetError{Cause: CauseLock, Budget: b.LockTimeout, cause: err}
	case sqlstateQueryCanceled:
		return &BudgetError{Cause: CauseStatement, Budget: b.StatementTimeout, cause: err}
	default:
		return nil
	}
}

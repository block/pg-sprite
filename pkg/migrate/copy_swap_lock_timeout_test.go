package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The run's lock timeout reaches every step that locks the table, its
// shadow, or the retained source: the shadow-side steps (build, fence,
// gate, swapped-table inspection, old-table drop), the copy chunks, the
// verification chunks, the flushes of captured changes, and the cutover,
// so a run told to give way after one second does so at each of them.
func TestCopySwapLockTimeoutReachesEveryStep(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{LockTimeout: time.Second}.runOptions(logger)

	assert.Equal(t, time.Second, got.Shadow.LockTimeout, "shadow build, fence, gate, swapped-table inspection, old-table drop")
	assert.Equal(t, time.Second, got.Copier.LockTimeout, "copy chunks")
	assert.Equal(t, time.Second, got.Checksum.LockTimeout, "verification chunks")
	assert.Equal(t, time.Second, got.Applier.LockTimeout, "flushes of captured changes")
	assert.Equal(t, time.Second, got.Cutover.LockTimeout, "cutover attempts")
}

// An unset lock timeout leaves every step at its own default, so a host
// that sets none runs each step exactly as before.
func TestCopySwapUnsetLockTimeoutKeepsEachStepsDefault(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{}.runOptions(logger)

	assert.Zero(t, got.Shadow.LockTimeout)
	assert.Zero(t, got.Copier.LockTimeout)
	assert.Zero(t, got.Checksum.LockTimeout)
	assert.Zero(t, got.Applier.LockTimeout)
	assert.Zero(t, got.Cutover.LockTimeout)
}

// A lock timeout the host set on Copier keeps bounding the copy chunks,
// since Copier is the host's sizing of the copy; the run's lock timeout
// still reaches every other step.
func TestCopySwapCopierLockTimeoutKeepsTheCopyChunks(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{
		LockTimeout: time.Second,
		Copier:      copier.Options{LockTimeout: 5 * time.Second},
	}.runOptions(logger)

	assert.Equal(t, 5*time.Second, got.Copier.LockTimeout)
	assert.Equal(t, time.Second, got.Shadow.LockTimeout)
	assert.Equal(t, time.Second, got.Checksum.LockTimeout)
	assert.Equal(t, time.Second, got.Applier.LockTimeout)
	assert.Equal(t, time.Second, got.Cutover.LockTimeout)
}

// A copy-and-swap step whose lock request waits out lock_timeout returns
// the server's error (SQLSTATE 55P03) as it stands, where a native step
// types the same wait as an *executor.BudgetError on the lock. The verdict
// gives both the lock budget's code, budget-lock-exceeded, so a host routes
// a run that gave way on its lock budget as it routes a native step that
// did; the run keeps its row and hold for a resume either way.
func TestCopySwapRunVerdictForALockTimeout(t *testing.T) {
	st := parseCopySwapStatement(t)

	// The swap's attempts can also run out on the server's own refusals. A
	// last attempt whose lock request waited out lock_timeout spent the
	// lock budget, as a reader outlasting the wait does.
	t.Run("a cutover whose last attempt waited out its lock timeout spent the lock budget", func(t *testing.T) {
		exhausted := &schemachange.LockRetriesExhaustedError{Schema: "billing", Table: "orders", Attempts: 3,
			Last: &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run billing.orders: %w: %w", schemachange.ErrCutoverRolledBack, exhausted))
		require.Error(t, err)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Equal(t, 3, v.Attempts)
		assert.True(t, v.WritesBlocked, "the fence stands for the resume")
		assert.Contains(t, v.Detail, "resumes from the row")
	})

	// A last attempt the server picked as a deadlock victim (40P01) did not
	// wait out a budget: a native step reports a deadlock as
	// execution-failed, and so does the cutover, still saying how many
	// attempts ran.
	t.Run("a cutover whose last attempt was a deadlock victim is an execution failure", func(t *testing.T) {
		exhausted := &schemachange.LockRetriesExhaustedError{Schema: "billing", Table: "orders", Attempts: 3,
			Last: &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run billing.orders: %w: %w", schemachange.ErrCutoverRolledBack, exhausted))
		require.Error(t, err)
		assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
		assert.Equal(t, 3, v.Attempts)
	})

	// A step outside the cutover — here a copy chunk — that waited out the
	// run's lock_timeout spent the same budget, with no cutover attempts to
	// report.
	t.Run("a step outside the cutover that waited out its lock timeout spent the lock budget", func(t *testing.T) {
		lockTimeout := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
		runErr := fmt.Errorf("run billing.orders: copy chunk 4: %w", lockTimeout)
		v, err := copySwapRunVerdict(st, holdFence, runErr)
		require.ErrorIs(t, err, runErr)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Zero(t, v.Attempts, "no cutover attempt ran")
		assert.True(t, v.WritesBlocked, "the fence stands for the resume")
		assert.Contains(t, v.Detail, "resumes from the row")
	})

	// A statement timeout is not the lock budget: it keeps the fallback.
	t.Run("a step that ran past its statement timeout is an execution failure", func(t *testing.T) {
		timeout := &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}
		assert.Equal(t, executor.CodeExecutionFailed, copySwapFailureCode(fmt.Errorf("run billing.orders: copy chunk 4: %w", timeout)))
	})

	// The lock timeout ranks below every code that outranks the fallback: a
	// cancellation, a breach, or a slot lag stop beside it keeps its own
	// code.
	t.Run("a lock timeout beside an outranking stop keeps that stop's code", func(t *testing.T) {
		lockTimeout := &pgconn.PgError{Code: "55P03"}
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagStreamBehind,
			Retained: 2 << 30, Unconfirmed: 2 << 30, Ceiling: 1 << 30}
		assert.Equal(t, executor.CodeCancelledByCaller, copySwapFailureCode(errors.Join(lockTimeout, context.Canceled)))
		assert.Equal(t, executor.CodeSlotLagExceeded, copySwapFailureCode(errors.Join(lockTimeout, lag)))
		assert.Equal(t, executor.CodeInvariantViolation, copySwapFailureCode(errors.Join(lockTimeout, schemachange.ErrInvariantViolation)))
	})

	// A code the executor types outranks the lock timeout too: a refused
	// table lock acquisition and a commit whose outcome is unknown each keep
	// their own code, which the host branches on before any lock budget.
	t.Run("a lock timeout beside an executor-typed code keeps that code", func(t *testing.T) {
		lockTimeout := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
		held := &dbconn.TableLockHeldError{Schema: "billing", Table: "orders", Holder: dbconn.TableLockHolder{PID: 4242}}
		assert.Equal(t, executor.CodeTableLockHeld,
			copySwapFailureCode(fmt.Errorf("run billing.orders: %w", errors.Join(held, lockTimeout))))
		unknown := &executor.CommitOutcomeUnknownError{Err: lockTimeout}
		assert.Equal(t, executor.CodeCommitOutcomeUnknown,
			copySwapFailureCode(fmt.Errorf("run billing.orders: %w", unknown)))
	})

	// A capture's lock timeout and a copy's data fault can stop the run
	// together, joined in either order. The rows fail the same way on a
	// rerun, so the data fault wins, never the retryable lock budget.
	t.Run("a lock timeout joined with a data fault in either order is a data fault", func(t *testing.T) {
		lockTimeout := fmt.Errorf("capture: %w", &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"})
		overflow := fmt.Errorf("copy chunk 4: %w", &pgconn.PgError{Code: "22003", Message: "numeric field overflow"})
		assert.Equal(t, executor.CodeDataFault, copySwapFailureCode(errors.Join(lockTimeout, overflow)))
		assert.Equal(t, executor.CodeDataFault, copySwapFailureCode(errors.Join(overflow, lockTimeout)))
	})
}

package migrate

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// lingeringReader is a holder as the executor's wait reports one the
// connected role can see.
func lingeringReader() *executor.LingeringHolderError {
	return &executor.LingeringHolderError{
		PID:             4123,
		Table:           "billing.invoices",
		Watched:         20 * time.Second,
		State:           "idle in transaction",
		TransactionAge:  62 * time.Second,
		ApplicationName: "reporting",
		QueryAge:        61 * time.Second,
	}
}

// wantLockHolder is lingeringReader as the verdict records it.
var wantLockHolder = &verdict.LockHolder{
	PID:             4123,
	Table:           "billing.invoices",
	Held:            20 * time.Second,
	State:           "idle in transaction",
	ApplicationName: "reporting",
	TransactionAge:  62 * time.Second,
	QueryAge:        61 * time.Second,
}

// Every verdict that ends on a lingering holder names it, wherever in the
// error's chain the holder sits: the refusal of a step run as written, a
// safer sequence's failed step, and a copy-and-swap cutover whose every
// attempt the holder outlasted.
func TestVerdictNamesTheLingeringHolder(t *testing.T) {
	st, err := statement.ParseOne("ALTER TABLE billing.invoices ADD COLUMN memo text")
	require.NoError(t, err)

	t.Run("a step run as written is refused naming the holder", func(t *testing.T) {
		v, refused := execRefusal(st, fmt.Errorf("wrapped: %w", lingeringReader()), false, false, false)
		require.True(t, refused)
		assert.Equal(t, wantLockHolder, v.LockHolder)
	})

	t.Run("a safer sequence's failed step names the holder", func(t *testing.T) {
		err := &executor.SequenceStepError{Step: 1, Total: 4, Kind: executor.StepBrief, Err: lingeringReader()}
		v := WithServerError(failureVerdict(st, err, executor.SequenceReport{}, false), err)
		assert.Equal(t, wantLockHolder, v.LockHolder)
		assert.Equal(t, "sequence step 1 of 4 failed; no earlier steps had committed — Code names the outcome and any state the failed step itself left; "+
			`backend 4123 (idle in transaction, transaction open for 1m2s, application "reporting", query started 1m1s ago) `+
			"held a lock on billing.invoices at every read of the 20s the step waited, the last read included, so the step did not request its lock and no reader or writer queued behind it", v.Detail,
			"the text verdict names the holder too")
	})

	t.Run("a copy-and-swap cutover names the holder", func(t *testing.T) {
		err := fmt.Errorf("run billing.invoices: cutover rolled back after 5 attempts: %w",
			errors.Join(errors.New("lock retries exhausted"), lingeringReader()))
		v := WithServerError(verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(copySwapFailureCode(err))}, err)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Equal(t, wantLockHolder, v.LockHolder)
	})

	t.Run("a create step whose foreign key waited names the holder in its detail too", func(t *testing.T) {
		err := fmt.Errorf("planned statement 1: %w", &executor.SequenceStepError{
			Step: 1, Total: 1, Kind: executor.StepBrief,
			SQL: "CREATE TABLE billing.notes (id int PRIMARY KEY, invoice_id int REFERENCES billing.invoices)",
			Err: lingeringReader(),
		})
		failed := verdict.Verdict{
			Outcome: verdict.OutcomeFailed,
			Code:    string(executor.OutcomeCode(err)),
			Detail:  createFailureDetail(err),
		}
		v := WithServerError(failed, err)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Equal(t, wantLockHolder, v.LockHolder)
		assert.Equal(t, "the step was not attempted: "+lingeringReader().Error()+
			"; it runs unchanged once no transaction holds a conflicting lock on the table; Code names the outcome", v.Detail,
			"the text verdict names the session lock_holder names")
	})

	t.Run("the end of a chain of overlapping readers is marked overlapped", func(t *testing.T) {
		chain := lingeringReader()
		chain.Overlapped = true
		v, refused := execRefusal(st, chain, false, false, false)
		require.True(t, refused)
		require.NotNil(t, v.LockHolder)
		assert.True(t, v.LockHolder.Overlapped)
		assert.False(t, wantLockHolder.Overlapped, "a single holder carries no overlapped key")
	})

	t.Run("a failure without a holder names none", func(t *testing.T) {
		err := &executor.BudgetError{Cause: executor.CauseLock, Budget: time.Second}
		v := WithServerError(verdict.Verdict{Outcome: verdict.OutcomeFailed}, err)
		assert.Nil(t, v.LockHolder)
	})
}

// lock_holder is set on a failed verdict only: a refused or executed
// verdict handed an error whose chain still holds a holder names none, so
// no verdict reads as if a session caused an outcome it did not.
func TestWithServerErrorNamesNoHolderOnAVerdictThatDidNotFail(t *testing.T) {
	err := fmt.Errorf("cutover: %w", lingeringReader())
	for _, outcome := range []verdict.Outcome{verdict.OutcomeRefused, verdict.OutcomeExecuted} {
		v := WithServerError(verdict.Verdict{Outcome: outcome, Code: string(executor.CodeBudgetLockExceeded)}, err)
		assert.Nil(t, v.LockHolder, "a %s verdict carries no lock_holder", outcome)
	}
}

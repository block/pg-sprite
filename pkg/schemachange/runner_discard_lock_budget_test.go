package schemachange

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

// Only the server's lock_timeout error (SQLSTATE 55P03) is typed as the
// discard's lock budget, with RunOptions.Shadow's lock timeout as its
// Budget and the server's error behind the BudgetError's Unwrap. A
// statement timeout (57014), a missing privilege (42501), and an error that
// is not the server's come back as they are, so none of them reads as a
// lock wait that ran out.
func TestLockBudgetStopTypesOnlyALockWaitThatRanOut(t *testing.T) {
	r := &Runner{opts: RunOptions{Shadow: Options{LockTimeout: 1500 * time.Millisecond}}}

	server := &pgconn.PgError{Code: "55P03"}
	got := r.lockBudgetStop(fmt.Errorf("drop shadow: %w", server))
	assert.Equal(t, executor.CodeBudgetLockExceeded, executor.OutcomeCode(got))
	budget, ok := errors.AsType[*executor.BudgetError](got)
	require.True(t, ok)
	assert.Equal(t, executor.CauseLock, budget.Cause)
	assert.Equal(t, 1500*time.Millisecond, budget.Budget)
	assert.Same(t, server, budget.Unwrap(), "the budget verdict unwraps to the server's error")

	for name, other := range map[string]error{
		"statement timeout":  fmt.Errorf("drop shadow: %w", &pgconn.PgError{Code: "57014"}),
		"missing privilege":  fmt.Errorf("drop shadow: %w", &pgconn.PgError{Code: "42501"}),
		"not a server error": errors.New("connection reset by peer"),
	} {
		got := r.lockBudgetStop(other)
		assert.Same(t, other, got, name)
		_, typed := errors.AsType[*executor.BudgetError](got)
		assert.False(t, typed, name)
	}
}

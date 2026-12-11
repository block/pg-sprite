package executor_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/executor"
)

// A partitioned build its caller stopped is coded cancelled-by-caller even
// when the interrupted step is a leaf build whose own invalid index would
// code it invalid-index-own-leftover: a rerun recovers that leftover itself.
// An unknown COMMIT and an invariant violation, in the step or in the
// cleanup, keep their own codes. The cleanup's error stays out of the chain,
// so a cap that ran out never reads as the caller's deadline.
func TestPartitionedIndexCancelErrorCode(t *testing.T) {
	leaf := &executor.InvalidIndexError{Schema: "billing", Index: "orders_uq_p1", Table: "orders_eu",
		Build: fmt.Errorf("%w: %w", executor.ErrCancelledByCaller, context.Canceled), Cleanup: executor.ErrBuildLeftInvalidIndex}
	capRanOut := fmt.Errorf("the cleanup ran out of its budget: %w", context.DeadlineExceeded)

	for _, tc := range []struct {
		name string
		err  *executor.PartitionedIndexCancelError
		want executor.Code
	}{
		{"a leaf build's leftover", &executor.PartitionedIndexCancelError{Err: leaf, Cause: context.Canceled}, executor.CodeCancelledByCaller},
		{"a cleanup that ran out of its cap", &executor.PartitionedIndexCancelError{Err: leaf, Cause: context.Canceled,
			Remaining: []string{`"billing"."orders_uq"`}, Unwind: capRanOut}, executor.CodeCancelledByCaller},
		{"an unknown commit", &executor.PartitionedIndexCancelError{Err: &executor.CommitOutcomeUnknownError{Err: context.Canceled}, Cause: context.Canceled},
			executor.CodeCommitOutcomeUnknown},
		{"an invariant violation in the cleanup", &executor.PartitionedIndexCancelError{Err: leaf, Cause: context.Canceled,
			Remaining: []string{`"billing"."orders_uq"`}, Unwind: executor.ErrInvariantViolation}, executor.CodeInvariantViolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("run schema change: %w", tc.err)
			assert.Equal(t, tc.want, executor.OutcomeCode(err))
			assert.ErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, context.DeadlineExceeded, "the cleanup's error is not the caller's")
		})
	}
	t.Run("a cancel from outside", func(t *testing.T) {
		outside := &executor.InvalidIndexError{Schema: "billing", Index: "orders_uq_p1", Table: "orders_eu",
			Build: executor.ErrCancelledExternally, Cleanup: executor.ErrBuildLeftInvalidIndex}
		err := fmt.Errorf("run schema change: %w", &executor.PartitionedIndexCancelError{Err: outside,
			Remaining: []string{`"billing"."orders_uq"`}, Unwind: capRanOut})
		assert.Equal(t, executor.CodeCancelledExternally, executor.OutcomeCode(err), "not the leaf's invalid-index-own-leftover")
		assert.ErrorIs(t, err, executor.ErrCancelledExternally)
		assert.NotErrorIs(t, err, context.Canceled, "the caller's context never ended")
		assert.NotErrorIs(t, err, context.DeadlineExceeded, "the cleanup's error is not the caller's")
	})
	t.Run("names the DROP INDEX of what remains", func(t *testing.T) {
		err := &executor.PartitionedIndexCancelError{Err: leaf, Cause: context.Canceled, Remaining: []string{`"billing"."orders_uq"`}, Unwind: capRanOut}
		assert.Contains(t, err.Error(), `DROP INDEX "billing"."orders_uq"`)
	})
}

package executor

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proofViolation is the validation failure a proof CHECK's rows produce.
func proofViolation() error {
	return fmt.Errorf("%w: %w", errAttachProofViolation, errors.New("check constraint violated"))
}

// The Kind values are what a host switches on, so they are pinned here
// rather than left to the unexported proof kinds they are spelled from.
func TestAttachProofViolationKindValues(t *testing.T) {
	assert.Equal(t, AttachProofViolationKind("bound"), AttachProofViolationBound)
	assert.Equal(t, AttachProofViolationKind("default"), AttachProofViolationDefault)
	assert.Equal(t, AttachProofViolationKind("parent"), AttachProofViolationParent)
	assert.Equal(t, AttachProofViolationKind("notnull"), AttachProofViolationNotNull)
}

// A violation whose DEFAULT-partition drop failed keeps both causes
// reachable, and the drop's failure decides the outcome code when
// OutcomeCode ranks it higher: a drop that ran out of its lock budget
// makes the outcome budget-lock-exceeded, which is retryable, while the
// typed violation still names the table and CHECK.
func TestAttachProofViolationWithAFailedDrop(t *testing.T) {
	violation := proofViolation()
	drop := &BudgetError{Cause: CauseLock, Budget: time.Second, cause: errors.New("lock timeout")}
	err := fmt.Errorf("attach: %w", &AttachProofViolationError{
		Schema: "app", Table: "orders_default", Constraint: "pgsprite_attach_default_0123456789abcdef",
		Kind: AttachProofViolationDefault, Err: violation, DropErr: drop,
	})

	typed, ok := errors.AsType[*AttachProofViolationError](err)
	require.True(t, ok)
	assert.Equal(t, "orders_default", typed.Table)
	assert.ErrorIs(t, err, errAttachProofViolation)
	assert.ErrorIs(t, err, drop)
	assert.Equal(t, CodeBudgetLockExceeded, OutcomeCode(err))

	typed.DropErr = nil
	assert.Equal(t, CodeDataFault, OutcomeCode(err), "without a failed drop the violation is a data fault")
	assert.NotErrorIs(t, err, drop)
}

// Error is the type's renderer: each kind says which rows break which CHECK
// and what the rerun needs.
func TestAttachProofViolationErrorText(t *testing.T) {
	violation := proofViolation()
	drop := errors.New("drop failed")
	for _, tc := range []struct {
		kind    AttachProofViolationKind
		dropErr error
		want    string
	}{
		{AttachProofViolationBound, nil, "rows of app.t fall outside the new partition's bound; its CHECK c stays NOT VALID and refuses new rows outside the bound; fix or move those rows, then rerun: " + violation.Error()},
		{AttachProofViolationParent, nil, "rows of app.t break the parent's CHECK c, which stays NOT VALID on it and refuses new rows that break it; fix those rows, then rerun: " + violation.Error()},
		{AttachProofViolationNotNull, nil, "rows of app.t hold NULL in a column the parent declares NOT NULL; the CHECK c stays NOT VALID and refuses new NULLs; fix those rows, then rerun: " + violation.Error()},
		{AttachProofViolationDefault, nil, "rows of the DEFAULT partition app.t fall inside the new partition's bound; its CHECK c was dropped, so its writes go on; move those rows into the new table, then rerun: " + violation.Error()},
		{AttachProofViolationDefault, drop, "rows of the DEFAULT partition app.t fall inside the new partition's bound, and the first drop of its CHECK c failed; while it stands it refuses new rows for the bound, so drop it if it is still there, move those rows, then rerun: " + violation.Error() + " (drop: drop failed)"},
	} {
		err := &AttachProofViolationError{Schema: "app", Table: "t", Constraint: "c", Kind: tc.kind, Err: violation, DropErr: tc.dropErr}
		assert.Equal(t, tc.want, err.Error(), "kind %s, drop failed: %t", tc.kind, tc.dropErr != nil)
	}
}

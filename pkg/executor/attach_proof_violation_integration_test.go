package executor

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Rows that break a proof CHECK stop the online attach with an
// *AttachProofViolationError a host reads through errors.As: the table the
// CHECK is on, the CHECK's exact name, and which proof it is, with no prose
// to parse. The code stays data-fault, and the error still unwraps to the
// proof-violation sentinel.
func TestAttachPartitionOnlineReportsAProofViolationTyped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		// A row of orders_2027 dated 2029 is outside the 2027 bound, so the
		// bound proof's VALIDATE fails. Its CHECK stays NOT VALID on
		// orders_2027, so the name the error carries is the one the catalog
		// holds.
		t.Run("a row of the new table outside the bound", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, ordersAttachParent)
			f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2029-01-01', 'eu', 1, 10)`)

			_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
			violation, ok := errors.AsType[*AttachProofViolationError](err)
			require.True(t, ok, "want an *AttachProofViolationError, got %v", err)
			left := f.proofConstraints(t, "orders_2027")
			require.Len(t, left, 1, "the bound proof stays NOT VALID")
			assert.Equal(t, f.schema, violation.Schema)
			assert.Equal(t, "orders_2027", violation.Table)
			assert.Equal(t, left[0], violation.Constraint)
			assert.Equal(t, AttachProofViolationBound, violation.Kind)
			assert.NoError(t, violation.DropErr, "the bound proof is not dropped")
			assert.ErrorIs(t, err, errAttachProofViolation)
			assert.Equal(t, CodeDataFault, OutcomeCode(err))
		})

		// A row of orders_default dated May 2027 is inside the new bound, so
		// the DEFAULT partition's proof fails its VALIDATE and is dropped
		// again; the error names the CHECK the step derived for that bound.
		t.Run("a row of the DEFAULT partition inside the bound", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, ordersAttachParent)
			f.exec(t, `INSERT INTO %[1]s.orders VALUES (8, '2027-05-01', 'eu', 1, 10)`)
			_, exclusion, err := f.derive(t, attachOrders2027Online)
			require.NoError(t, err)
			wantName := f.proofOn(t, attachProofDefault, "orders_default", exclusion).name()

			_, err = f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
			violation, ok := errors.AsType[*AttachProofViolationError](err)
			require.True(t, ok, "want an *AttachProofViolationError, got %v", err)
			assert.Equal(t, f.schema, violation.Schema)
			assert.Equal(t, "orders_default", violation.Table)
			assert.Equal(t, wantName, violation.Constraint)
			assert.Equal(t, AttachProofViolationDefault, violation.Kind)
			assert.NoError(t, violation.DropErr, "the DEFAULT partition's proof was dropped")
			assert.Empty(t, f.proofConstraints(t, "orders_default"))
			assert.ErrorIs(t, err, errAttachProofViolation)
			assert.Equal(t, CodeDataFault, OutcomeCode(err))
		})
	})
}

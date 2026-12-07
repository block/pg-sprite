package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// These tests abandon an online attach that stopped on its rows, and list
// and drop the CHECKs it left, the way a host that will not rerun the
// statement cleans up.

// leftovers lists the leftovers of the orders_2027 attach.
func (f attachProofFixture) leftovers(t *testing.T) []AttachLeftover {
	t.Helper()
	left, err := f.listLeftovers(t)
	require.NoError(t, err)
	return left
}

// listLeftovers lists the leftovers of the orders_2027 attach and returns
// the list's refusal too.
func (f attachProofFixture) listLeftovers(t *testing.T) ([]AttachLeftover, error) {
	t.Helper()
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
	require.NoError(t, err)
	return AttachLeftovers(t.Context(), f.pool, pt, fmt.Sprintf(attachOrders2027Online, f.schema))
}

// dropLeftovers drops the leftovers of the orders_2027 attach.
func (f attachProofFixture) dropLeftovers(t *testing.T, left []AttachLeftover) ([]AttachLeftover, error) {
	t.Helper()
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
	require.NoError(t, err)
	return DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, fmt.Sprintf(attachOrders2027Online, f.schema), left, attachFlowOptions.HolderWait)
}

// A row of orders_2027 outside the 2027 bound stops the run at the bound
// proof's validation, which leaves the CHECK NOT VALID on the table; the run
// takes nothing off the DEFAULT partition, where it added nothing. A DEFAULT
// partition proof whose withdrawal failed is left there by hand. The list
// names both, by kind, and the drop takes both off, reporting each once
// though the host asks for each twice, after which the list is empty and
// nothing wearing the proof prefix is left on either table.
func TestDropAttachLeftoversTakesOffTheProofsARunStoppedOnItsRowsLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2028-06-01', 'eu', 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		assert.Equal(t, CodeDataFault, OutcomeCode(err))
		bound := f.proofConstraints(t, "orders_2027")
		require.Len(t, bound, 1)
		_, exclusion, err := f.derive(t, attachOrders2027Online)
		require.NoError(t, err)
		deflt := f.proofOn(t, attachProofDefault, "orders_default", exclusion)
		_, err = ensureAttachProof(t.Context(), f.pool, deflt, attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)

		left := f.leftovers(t)
		want := []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound[0], Validated: false},
			{Kind: AttachLeftoverDefaultProof, Schema: f.schema, Table: "orders_default", Constraint: deflt.name(), Validated: true},
		}
		assert.Equal(t, want, left)

		dropped, err := f.dropLeftovers(t, append(left, left...))
		require.NoError(t, err)
		assert.Equal(t, want, dropped, "an entry asked for twice is dropped and reported once")
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
		assert.Empty(t, f.leftovers(t))

		again, err := f.dropLeftovers(t, left)
		require.NoError(t, err, "a leftover already gone is skipped")
		assert.Empty(t, again)
	})
}

// While another session holds the parent's advisory table lock, as a run on
// the parent does, the drop is refused with table-lock-held before it lists
// or drops anything, and the bound proof the stopped run left is still
// there.
func TestDropAttachLeftoversRefusesAParentWhoseLockAnotherSessionHolds(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2028-06-01', 'eu', 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		left := f.leftovers(t)
		require.Len(t, left, 1, "%+v", left)

		lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: f.url}, f.schema, "orders")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

		dropped, err := f.dropLeftovers(t, left)
		_, held := errors.AsType[*dbconn.TableLockHeldError](err)
		assert.True(t, held, "%v", err)
		assert.Equal(t, CodeTableLockHeld, OutcomeCode(err))
		assert.Empty(t, dropped)
		assert.Equal(t, left, f.leftovers(t), "the bound proof is still there")
	})
}

// A NULL in a column the parent declares NOT NULL stops the run at the NOT
// NULL helper's validation: the bound proof is validated and the helper
// stays NOT VALID. Before the drop, the helper is replaced by a CHECK of the
// same name and another expression, which the attach did not add. The drop
// takes the bound proof off and refuses that CHECK, leaving it as it is, and
// the list never names it.
func TestDropAttachLeftoversRefusesACheckUnderTheHelpersNameItDidNotAdd(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2027-06-01', NULL, 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)

		left := f.leftovers(t)
		require.Len(t, left, 2, "%+v", left)
		assert.Equal(t, AttachLeftoverBoundProof, left[0].Kind)
		assert.True(t, left[0].Validated)
		helper := left[1]
		assert.Equal(t, AttachLeftover{Kind: AttachLeftoverNotNullHelper, Schema: f.schema, Table: "orders_2027", Constraint: helper.Constraint, Validated: false}, helper)
		assert.True(t, strings.HasPrefix(helper.Constraint, attachProofNamePrefix+string(attachProofNotNull)+"_"), helper.Constraint)
		assert.Equal(t, map[string]bool{left[0].Constraint: true, "orders_total_check": true, helper.Constraint: false}, f.checks(t, "orders_2027"))

		_, err = f.pool.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{f.schema, "orders_2027"}.Sanitize()+
			" DROP CONSTRAINT "+pgx.Identifier{helper.Constraint}.Sanitize()+
			", ADD CONSTRAINT "+pgx.Identifier{helper.Constraint}.Sanitize()+" CHECK (total IS NOT NULL) NOT VALID")
		require.NoError(t, err)

		dropped, err := f.dropLeftovers(t, left)
		require.ErrorIs(t, err, errAttachProofNameTaken)
		assert.Equal(t, CodeAttachPartitionProofNameTaken, OutcomeCode(err))
		assert.Equal(t, left[:1], dropped, "the bound proof, asked for first, is dropped")
		var expr string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_catalog.pg_get_expr(conbin, conrelid) FROM pg_catalog.pg_constraint
			WHERE conrelid = $1::regclass AND conname = $2`, pgx.Identifier{f.schema, "orders_2027"}.Sanitize(), helper.Constraint).Scan(&expr))
		assert.Equal(t, "(total IS NOT NULL)", expr, "the CHECK the attach did not add is left as it is")
		assert.Empty(t, f.leftovers(t), "the list does not name it")
	})
}

// A NULL stops the run at the NOT NULL helper: the bound proof is validated
// and the helper stays NOT VALID, both on orders_2027. Asking for each twice
// drops and reports each once, since the two differ only in kind and name.
func TestDropAttachLeftoversReportsEachOfTwoLeftoversOnOneTableOnce(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2027-06-01', NULL, 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		left := f.leftovers(t)
		require.Len(t, left, 2, "%+v", left)
		assert.Equal(t, "orders_2027", left[0].Table)
		assert.Equal(t, "orders_2027", left[1].Table)

		dropped, err := f.dropLeftovers(t, append(left, left...))

		require.NoError(t, err)
		assert.Equal(t, left, dropped)
		assert.Empty(t, f.leftovers(t))
	})
}

// The bound proof is taken by its reserved name alone, because the server
// prints a rendered bound differently from the statement. A CHECK of another
// expression put under that name is listed as the bound proof and dropped.
func TestDropAttachLeftoversTakesACheckUnderTheBoundProofsNameAsTheProof(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2028-06-01', 'eu', 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		bound := f.proofConstraints(t, "orders_2027")
		require.Len(t, bound, 1)
		_, err = f.pool.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{f.schema, "orders_2027"}.Sanitize()+
			" DROP CONSTRAINT "+pgx.Identifier{bound[0]}.Sanitize()+
			", ADD CONSTRAINT "+pgx.Identifier{bound[0]}.Sanitize()+" CHECK (id > 0) NOT VALID")
		require.NoError(t, err)

		left := f.leftovers(t)
		want := []AttachLeftover{{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound[0], Validated: false}}
		assert.Equal(t, want, left)
		dropped, err := f.dropLeftovers(t, left)

		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
	})
}

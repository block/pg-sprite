package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// These tests list and drop what an abandoned online attach left when the
// parent's shape or the tables have changed since the run stopped, and when
// a holder outlasts the drop's wait.

// stopAtBoundProof runs the orders_2027 attach with a row outside the 2027
// bound in orders_2027, which stops the run at the bound proof's validation
// and leaves the CHECK NOT VALID. It returns the bound proof.
func (f attachProofFixture) stopAtBoundProof(t *testing.T) attachProof {
	t.Helper()
	f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2028-06-01', 'eu', 1, 10)`)
	_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
	require.ErrorIs(t, err, errAttachProofViolation)
	check, _, err := f.derive(t, attachOrders2027Online)
	require.NoError(t, err)
	return f.proofOn(t, attachProofBound, "orders_2027", check)
}

// defaultProofOn is the DEFAULT partition proof of the orders_2027 attach,
// on table.
func (f attachProofFixture) defaultProofOn(t *testing.T, table string) attachProof {
	t.Helper()
	_, exclusion, err := f.derive(t, attachOrders2027Online)
	require.NoError(t, err)
	return f.proofOn(t, attachProofDefault, table, exclusion)
}

// A parent with no DEFAULT partition gets no DEFAULT proof from a run, so a
// run stopped at the bound proof leaves the bound proof alone. The list
// names exactly that CHECK, and the drop takes it off.
func TestAttachLeftoversListsNoDefaultProofForAParentWithoutADefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.orders_2027 (
				id bigint,
				day date
			);
			INSERT INTO %[1]s.orders_2027 VALUES (1, '2028-06-01')`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		check, _, err := f.derive(t, attachOrders2027Online)
		require.NoError(t, err)
		bound := f.proofOn(t, attachProofBound, "orders_2027", check)

		left := f.leftovers(t)
		want := []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound.name(), Validated: false},
		}
		assert.Equal(t, want, left)

		dropped, err := f.dropLeftovers(t, left)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
	})
}

// The online attach adds a proof only to a DEFAULT partition that is a
// plain table. After the run stopped at the bound proof, the DEFAULT
// partition is replaced by one partitioned by day, and a CHECK is put
// on it under the DEFAULT proof's name. The list skips that partition, so
// it names only the bound proof, and the drop leaves the partitioned
// DEFAULT partition's CHECK as it is.
func TestAttachLeftoversSkipsTheProofOfAPartitionedDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		bound := f.stopAtBoundProof(t)
		f.exec(t, `
			ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_default;
			CREATE TABLE %[1]s.orders_default_by_day PARTITION OF %[1]s.orders
				DEFAULT
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_default_2030 PARTITION OF %[1]s.orders_default_by_day
				FOR VALUES FROM ('2030-01-01') TO ('2031-01-01')`)
		deflt := f.defaultProofOn(t, "orders_default_by_day")
		_, err := f.pool.Exec(t.Context(), deflt.addSQL())
		require.NoError(t, err)

		left := f.leftovers(t)
		want := []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound.name(), Validated: false},
		}
		assert.Equal(t, want, left, "the partitioned DEFAULT partition's CHECK is not listed")

		dropped, err := f.dropLeftovers(t, left)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
		assert.Equal(t, []string{deflt.name()}, f.proofConstraints(t, "orders_default_by_day"),
			"the partitioned DEFAULT partition's CHECK is left as it is")
	})
}

// A run that stops between the DEFAULT proof's ADD and its VALIDATE leaves
// the CHECK NOT VALID on the DEFAULT partition, enforced for new rows. The
// list names it as not validated, beside the bound proof the run stopped
// on, and the drop takes both off.
func TestDropAttachLeftoversTakesOffANotValidDefaultProof(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		bound := f.stopAtBoundProof(t)
		deflt := f.defaultProofOn(t, "orders_default")
		_, err := f.pool.Exec(t.Context(), deflt.addSQL())
		require.NoError(t, err)

		left := f.leftovers(t)
		want := []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound.name(), Validated: false},
			{Kind: AttachLeftoverDefaultProof, Schema: f.schema, Table: "orders_default", Constraint: deflt.name(), Validated: false},
		}
		assert.Equal(t, want, left)

		dropped, err := f.dropLeftovers(t, left)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
	})
}

// After the run stopped at the bound proof, the CHECK is replaced by a
// UNIQUE constraint under the same name. A constraint that is not a CHECK
// is never taken for the proof: the list is refused with
// attach-partition-proof-name-taken, and so is the drop of the list the
// host was shown before, which drops nothing and leaves the UNIQUE
// constraint as it is.
func TestAttachLeftoversRefusesAUniqueConstraintUnderTheBoundProofsName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		bound := f.stopAtBoundProof(t)
		left := f.leftovers(t)
		require.Equal(t, []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound.name(), Validated: false},
		}, left)
		name := pgx.Identifier{bound.name()}.Sanitize()
		f.exec(t, `
			ALTER TABLE %[1]s.orders_2027
				DROP CONSTRAINT `+name+`,
				ADD CONSTRAINT `+name+` UNIQUE (id)`)

		listed, err := f.listLeftovers(t)
		require.ErrorIs(t, err, errAttachProofNameTaken)
		assert.Equal(t, CodeAttachPartitionProofNameTaken, OutcomeCode(err))
		assert.Nil(t, listed)

		dropped, err := f.dropLeftovers(t, left)
		require.ErrorIs(t, err, errAttachProofNameTaken)
		assert.Equal(t, CodeAttachPartitionProofNameTaken, OutcomeCode(err))
		assert.Empty(t, dropped)
		var contype string
		require.NoError(t, f.pool.QueryRow(t.Context(), `
			SELECT contype::text
			FROM pg_catalog.pg_constraint
			WHERE conrelid = $1::regclass
			  AND conname = $2`,
			pgx.Identifier{f.schema, "orders_2027"}.Sanitize(), bound.name()).Scan(&contype))
		assert.Equal(t, "u", contype, "the UNIQUE constraint is left as it is")
	})
}

// attachLeftoversHolderWait is how long the drop below waits outside the
// lock queue for the reader that never ends.
const attachLeftoversHolderWait = 2 * time.Second

// attachLeftoversDropLockTimeout is the lock_timeout of the pool the drop
// below requests its lock under once the wait runs out.
const attachLeftoversDropLockTimeout = 200 * time.Millisecond

// attachLeftoversDropSlack is what the drop below may take beyond its wait
// and its lock budget: the table lock's session, the list, and the reads of
// the lock holders.
const attachLeftoversDropSlack = 3 * time.Second

// attachLeftoversDropDeadline ends the drop below if its wait were not
// bounded by the holder wait, so the test fails rather than hangs.
const attachLeftoversDropDeadline = 30 * time.Second

// A reader holds orders_2027 and never ends. The drop waits outside the
// lock queue for no longer than the holder wait, then requests the table's
// lock under the pool's lock_timeout, which the reader outlasts too: the
// drop fails on its lock budget within the holder wait and that budget,
// drops nothing, and the bound proof is still listed.
func TestDropAttachLeftoversWaitsForAHolderNoLongerThanTheHolderWait(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.stopAtBoundProof(t)
		left := f.leftovers(t)
		require.Len(t, left, 1, "%+v", left)
		pool := f.poolWithLockTimeout(t, attachLeftoversDropLockTimeout)
		release, _ := f.holdLock(t, "orders_2027", "ACCESS SHARE")
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), attachLeftoversDropDeadline)
		defer cancel()

		started := time.Now()
		dropped, err := DropAttachLeftovers(ctx, dbconn.Config{URL: f.url}, pool, pt, fmt.Sprintf(attachOrders2027Online, f.schema),
			left, attachLeftoversHolderWait)
		elapsed := time.Since(started)

		budget, ok := errors.AsType[*BudgetError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, CauseLock, budget.Cause)
		assert.Equal(t, attachLeftoversDropLockTimeout, budget.Budget)
		assert.Equal(t, CodeBudgetLockExceeded, OutcomeCode(err))
		assert.Empty(t, dropped)
		assert.GreaterOrEqual(t, elapsed, attachLeftoversHolderWait-lockHolderReadReserve, "the drop waited out the holder wait first")
		assert.Less(t, elapsed, attachLeftoversHolderWait+attachLeftoversDropLockTimeout+attachLeftoversDropSlack,
			"the wait ended at the holder wait")
		release()
		assert.Equal(t, left, f.leftovers(t), "the bound proof is still there")
	})
}

// The table the statement attaches is dropped after the run stopped, with
// the bound proof on it and a DEFAULT proof left on the DEFAULT partition.
// The list resolves the table first, so it is refused with
// attach-partition-table, and the drop is refused the same way before it
// drops anything: the DEFAULT proof stays on the DEFAULT partition.
func TestAttachLeftoversRefusesATableDroppedSinceTheStop(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.stopAtBoundProof(t)
		deflt := f.defaultProofOn(t, "orders_default")
		_, err := ensureAttachProof(t.Context(), f.pool, deflt, attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)
		left := f.leftovers(t)
		require.Len(t, left, 2, "%+v", left)
		f.exec(t, `DROP TABLE %[1]s.orders_2027`)

		listed, err := f.listLeftovers(t)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Nil(t, listed)

		dropped, err := f.dropLeftovers(t, left)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, dropped)
		assert.Equal(t, []string{deflt.name()}, f.proofConstraints(t, "orders_default"), "the DEFAULT proof is left there")
	})
}

// The parent is dropped after the run stopped, taking its partitions with
// it; orders_2027, never attached, keeps the bound proof. The list resolves
// the parent first, so it is refused with not-partitioned-table, and the
// drop is refused the same way before it drops anything: the bound proof
// stays on orders_2027.
func TestAttachLeftoversRefusesAParentDroppedSinceTheStop(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		bound := f.stopAtBoundProof(t)
		left := f.leftovers(t)
		require.Len(t, left, 1, "%+v", left)
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
		require.NoError(t, err)
		sql := fmt.Sprintf(attachOrders2027Online, f.schema)
		f.exec(t, `DROP TABLE %[1]s.orders`)

		listed, err := AttachLeftovers(t.Context(), f.pool, pt, sql)
		require.ErrorIs(t, err, ErrNotPartitionedTable)
		assert.Equal(t, CodeNotPartitionedTable, OutcomeCode(err))
		assert.Nil(t, listed)

		dropped, err := DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, sql, left, attachFlowOptions.HolderWait)
		require.ErrorIs(t, err, ErrNotPartitionedTable)
		assert.Equal(t, CodeNotPartitionedTable, OutcomeCode(err))
		assert.Empty(t, dropped)
		assert.Equal(t, []string{bound.name()}, f.proofConstraints(t, "orders_2027"), "the bound proof is left there")
	})
}

// A NULL in region, which the parent declares NOT NULL, stops the run at
// the NOT NULL helper's validation: the bound proof is validated and the
// helper, named from the server's print of the parent's NOT NULL columns,
// stays NOT VALID. The list names both, and the drop takes both off,
// leaving only the copy of the parent's CHECK the run gave the table.
func TestDropAttachLeftoversTakesOffTheNotNullHelperARunStoppedOnANullLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `INSERT INTO %[1]s.orders_2027 VALUES (4, '2027-06-01', NULL, 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		check, _, err := f.derive(t, attachOrders2027Online)
		require.NoError(t, err)
		bound := f.proofOn(t, attachProofBound, "orders_2027", check)
		helper := f.attachTable(t, "orders_2027").proof(attachProofNotNull,
			"((id IS NOT NULL) AND (day IS NOT NULL) AND (region IS NOT NULL))", "")

		left := f.leftovers(t)
		want := []AttachLeftover{
			{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2027", Constraint: bound.name(), Validated: true},
			{Kind: AttachLeftoverNotNullHelper, Schema: f.schema, Table: "orders_2027", Constraint: helper.name(), Validated: false},
		}
		assert.Equal(t, want, left)

		dropped, err := f.dropLeftovers(t, left)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Equal(t, map[string]bool{"orders_total_check": true}, f.checks(t, "orders_2027"))
		assert.Empty(t, f.leftovers(t))
	})
}

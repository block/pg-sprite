package executor

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests run the online attach of a DEFAULT partition when the
// parent's partitions change after its proof was rendered from them, and
// when the table carries a bound proof an earlier attach left.

// numsWithRest is a parent with two range partitions and a standalone
// table whose one row lies outside both, to attach as the DEFAULT
// partition.
const numsWithRest = `
	CREATE TABLE %[1]s.nums (
		n int
	) PARTITION BY RANGE (n);
	CREATE TABLE %[1]s.nums_low PARTITION OF %[1]s.nums
		FOR VALUES FROM (1) TO (10);
	CREATE TABLE %[1]s.nums_mid PARTITION OF %[1]s.nums
		FOR VALUES FROM (10) TO (20);
	CREATE TABLE %[1]s.nums_rest (
		n int
	);
	INSERT INTO %[1]s.nums_rest VALUES (50)`

// numsRestDefault is the attach the tests run.
const numsRestDefault = `ALTER TABLE %[1]s.nums ATTACH PARTITION %[1]s.nums_rest DEFAULT`

// defaultProofTarget renders the proof of attaching nums_rest as the
// DEFAULT partition from nums's partitions as they are now, and adds it,
// validated, as the flow's proof step does. It returns the attach step's
// target and the SQL the step runs, so a test can change the partitions
// right before the step requests its lock.
func (f attachProofFixture) defaultProofTarget(t *testing.T) (attachPartitionTarget, string) {
	t.Helper()
	attachSQL := fmt.Sprintf(numsRestDefault, f.schema)
	st, err := statement.ParseOne(attachSQL)
	require.NoError(t, err)
	attach, _, err := statement.AttachedPartition(attachSQL)
	require.NoError(t, err)
	parentOID := f.parentOIDOf(t, "nums")
	check, _, err := deriveAttachBoundCheck(t.Context(), briefTx{pool: f.pool}, parentOID, attach.Bound)
	require.NoError(t, err)
	target := attachPartitionTarget{st: st, searchPath: AttemptSearchPath(f.schema, nil), parentOID: parentOID,
		bound: f.proofOn(t, attachProofBound, "nums_rest", check)}
	_, err = ensureAttachProof(t.Context(), f.pool, target.bound, attachProofTestBudget, 0, nil, nil)
	require.NoError(t, err)
	return target, attachSQL
}

// attachAfter runs the attach step of target, running change right before
// the step requests the ATTACH's lock.
func (f attachProofFixture) attachAfter(t *testing.T, target attachPartitionTarget, attachSQL, change string) error {
	t.Helper()
	beforeTheLock := func(_ progress.Operation, sql string) {
		if sql == attachSQL {
			f.exec(t, change)
		}
	}
	_, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, beforeTheLock)
	return err
}

// The attach step reads the parent's partitions again under the ATTACH's
// lock. A partition created after the step's first read, here right before
// it requests the lock, changes them, and the step refuses the attach, whose
// proof would no longer imply the DEFAULT partition's constraint. The
// rerun renders the proof from the new partitions, drops the old one, and
// attaches.
func TestAttachPartitionOnlineRefusesADefaultAttachWhosePartitionsChangedUnderIt(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, numsWithRest)
		target, attachSQL := f.defaultProofTarget(t)

		err := f.attachAfter(t, target, attachSQL, `CREATE TABLE %[1]s.nums_high PARTITION OF %[1]s.nums
			FOR VALUES FROM (100) TO (200)`)
		require.ErrorIs(t, err, errAttachProofsNotOfTheBound)
		assert.Empty(t, f.partitionBound(t, "nums_rest"))

		rep := f.requireDefaultAttachedWithoutAScan(t, "nums", "nums_rest", numsRestDefault)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepBoundProof, Name: target.bound.name(), Action: "dropped"})
	})
}

// nums_low is detached and attached again under a narrower bound right
// before the step requests its lock. It keeps its OID, so only its bound
// tells the partitions apart from the ones the proof was rendered from; the
// step refuses the attach rather than let the ATTACH scan nums_rest.
func TestAttachPartitionOnlineRefusesADefaultAttachWhoseNeighborWasReBoundUnderIt(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, numsWithRest)
		target, attachSQL := f.defaultProofTarget(t)

		err := f.attachAfter(t, target, attachSQL, `
			ALTER TABLE %[1]s.nums DETACH PARTITION %[1]s.nums_low;
			ALTER TABLE %[1]s.nums ATTACH PARTITION %[1]s.nums_low
				FOR VALUES FROM (1) TO (5)`)
		require.ErrorIs(t, err, errAttachProofsNotOfTheBound)
		assert.Empty(t, f.partitionBound(t, "nums_rest"))
	})
}

// nums_low is put into a detach right before the step requests its lock,
// the state an interrupted DETACH PARTITION ... CONCURRENTLY leaves, marked
// in the catalog as other tests here do. Its OID and bound are unchanged,
// but the server's DEFAULT constraint may no longer count it, so the step
// refuses the attach.
func TestAttachPartitionOnlineRefusesADefaultAttachWhoseNeighborStartedADetachUnderIt(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, numsWithRest)
		target, attachSQL := f.defaultProofTarget(t)

		err := f.attachAfter(t, target, attachSQL, `UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
			WHERE inhrelid = '%[1]s.nums_low'::regclass`)
		require.ErrorIs(t, err, errAttachProofsNotOfTheBound)
		assert.Empty(t, f.partitionBound(t, "nums_rest"))
	})
}

// A partition whose detach has not finished may or may not count toward
// the server's DEFAULT constraint, so no proof can be rendered beside it:
// the run refuses before it adds anything, and names the cure.
func TestAttachPartitionOnlineRefusesADefaultAttachBesideADetachPendingPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, numsWithRest)
		f.exec(t, `UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
			WHERE inhrelid = '%[1]s.nums_low'::regclass`)

		_, err := f.attachOnlineTo(t, "nums", f.pool, numsRestDefault, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, ErrPartitionDetachPending)
		assert.Empty(t, f.proofConstraints(t, "nums_rest"))
		assert.Empty(t, f.partitionBound(t, "nums_rest"))
	})
}

// orders_2027 was first attached as the DEFAULT partition while it held a
// row of orders_2026's bound: the run stopped and left that proof NOT VALID
// on it. Once the row is gone, the table is attached under its own range
// instead. That run drops the DEFAULT proof, which would otherwise stay on
// the partition and refuse rows of orders_2026's range if it ever took
// them, and leaves the table's own CHECK, whose name carries no reserved
// prefix, where it is.
func TestAttachPartitionOnlineDropsAnEarlierDefaultProofWhenItAttachesForValues(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `
			ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_default;
			ALTER TABLE %[1]s.orders_2027 ADD CONSTRAINT orders_2027_region_known
				CHECK (region IN ('eu', 'us'));
			INSERT INTO %[1]s.orders_2027 VALUES (4, '2026-05-01', 'eu', 1, 10)`)
		_, err := f.attachOnline(t, f.pool, `ALTER TABLE %[1]s.orders
			ATTACH PARTITION orders_2027 DEFAULT`, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "%v", err)
		f.exec(t, `DELETE FROM %[1]s.orders_2027 WHERE id = 4`)

		rep, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Contains(t, rep.Steps, AttachPartitionStep{
			Kind: AttachPartitionStepBoundProof, Name: violation.Constraint, Action: attachPartitionStepDropped,
		})
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
		var kept bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint
			WHERE conrelid = $1::regclass AND conname = 'orders_2027_region_known')`,
			fmt.Sprintf("%s.orders_2027", f.schema)).Scan(&kept))
		assert.True(t, kept, "the table's own CHECK stays")
	})
}

// A DEFAULT attach of orders_default stopped on a row of orders_2026's
// bound and left its proof, rendered from the partitions then. A partition
// created since changes the proof the statement renders now, and its name,
// yet the list still finds the old proof by the reserved prefix, and the
// drop takes it off.
func TestAttachLeftoversListsADefaultProofLeftUnderOtherPartitions(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `
			ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_default;
			INSERT INTO %[1]s.orders_default VALUES (9, '2026-05-01', 'eu', 1, 10)`)
		const attachDefaultSQL = `ALTER TABLE %[1]s.orders ATTACH PARTITION orders_default DEFAULT`
		attachDefault := fmt.Sprintf(attachDefaultSQL, f.schema)
		_, err := f.attachOnline(t, f.pool, attachDefaultSQL, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "%v", err)
		f.exec(t, `CREATE TABLE %[1]s.orders_2028 PARTITION OF %[1]s.orders
			FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)

		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
		require.NoError(t, err)
		left, err := AttachLeftovers(t.Context(), f.pool, pt, attachDefault)
		require.NoError(t, err)
		want := []AttachLeftover{{
			Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_default",
			Constraint: violation.Constraint, Validated: false,
		}}
		assert.Equal(t, want, left)

		dropped, err := DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, attachDefault, left, attachFlowOptions.HolderWait)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
	})
}

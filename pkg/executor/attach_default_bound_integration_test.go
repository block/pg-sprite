package executor

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests run the online attach of a DEFAULT partition. The table's
// proof is the NOT of every other partition's bound, rendered from the
// parent's partitions, and once it is validated the ATTACH scans nothing.
// The server reports the skipped scan at DEBUG1, as for every other attach
// (attach_bound_check_integration_test.go).

// requireDefaultAttachedWithoutAScan runs the online attach of attachSQL
// under parent on a pool that collects the server's debug notices, and
// requires that it attached table as the DEFAULT partition, that the ATTACH
// after the proof's validation scanned nothing, and that the table keeps no
// proof CHECK.
func (f attachProofFixture) requireDefaultAttachedWithoutAScan(t *testing.T, parent, table, attachSQL string) AttachPartitionReport {
	t.Helper()
	pool, notices := f.debugPool(t)
	rep, err := f.attachOnlineTo(t, parent, pool, attachSQL, attachFlowOptions, RunStep{})
	require.NoError(t, err)
	assert.True(t, rep.Attached)
	assert.Equal(t, "DEFAULT", rep.Bound)
	got := notices()
	implied := lastIndex(got, fmt.Sprintf("partition constraint for table %q is implied by existing constraints", table))
	require.GreaterOrEqual(t, implied, 0, "the ATTACH found its partition constraint implied: %q", got)
	for _, n := range got[implied:] {
		assert.False(t, strings.HasPrefix(n, "verifying table"), "the attach scanned a table: %s", n)
	}
	assert.Equal(t, "DEFAULT", f.partitionBound(t, table))
	assert.Empty(t, f.proofConstraints(t, table))
	return rep
}

// A range key of two columns, three partitions in an order their bounds do
// not sort in, one of them with an equal first column and MINVALUE: the
// proof is NOT of the key's IS NOT NULL terms and the OR of the three
// bounds, which the server accepts as its DEFAULT partition's constraint.
// The table's rows lie outside every bound or have a NULL in the key, as a
// DEFAULT partition's rows may.
func TestAttachPartitionOnlineAttachesARangeDefaultPartitionWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.readings (
				site int,
				slot int,
				value text
			) PARTITION BY RANGE (site, slot);
			CREATE TABLE %[1]s.readings_5 PARTITION OF %[1]s.readings
				FOR VALUES FROM (5, 0) TO (6, 0);
			CREATE TABLE %[1]s.readings_1 PARTITION OF %[1]s.readings
				FOR VALUES FROM (1, 1) TO (2, 1);
			CREATE TABLE %[1]s.readings_7 PARTITION OF %[1]s.readings
				FOR VALUES FROM (7, MINVALUE) TO (7, 5);
			CREATE TABLE %[1]s.readings_rest (
				site int,
				slot int,
				value text
			);
			INSERT INTO %[1]s.readings_rest VALUES
				(100, 1, 'far'),
				(7, 5, 'just past readings_7'),
				(NULL, 3, 'no site'),
				(5, NULL, 'no slot')`)

		rep := f.requireDefaultAttachedWithoutAScan(t, "readings", "readings_rest", `ALTER TABLE %[1]s.readings
			ATTACH PARTITION readings_rest DEFAULT`)
		require.Len(t, rep.Steps, 1)
		assert.Equal(t, AttachPartitionStep{Kind: AttachPartitionStepBoundProof, Name: rep.Steps[0].Name, Action: "added"}, rep.Steps[0])

		again, err := f.attachOnlineTo(t, "readings", f.pool, `ALTER TABLE %[1]s.readings
			ATTACH PARTITION readings_rest DEFAULT`, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, again.Attached, "a rerun finds the table attached as the DEFAULT partition")
		assert.Empty(t, again.Steps)
	})
}

// A list key under COLLATE "C" whose partitions list more values than the
// server's implication proof expands one by one: the proof's array then has
// to be the server's own, every value sorted by the key's collation, where
// 'B' sorts before 'a'. One partition takes NULL, so the proof keeps the
// table's NULLs out too.
func TestAttachPartitionOnlineAttachesAListDefaultPartitionOfManyValuesWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		var lower, upper []string
		for i := range 60 {
			lower = append(lower, fmt.Sprintf("'a%02d'", 59-i))
			upper = append(upper, fmt.Sprintf("'B%02d'", i))
		}
		f.exec(t, fmt.Sprintf(`
			CREATE TABLE %%[1]s.tickets (
				id bigint,
				code text COLLATE "C"
			) PARTITION BY LIST (code);
			CREATE TABLE %%[1]s.tickets_lower PARTITION OF %%[1]s.tickets
				FOR VALUES IN (%s);
			CREATE TABLE %%[1]s.tickets_upper PARTITION OF %%[1]s.tickets
				FOR VALUES IN (%s, NULL);
			CREATE TABLE %%[1]s.tickets_other (
				id bigint,
				code text COLLATE "C"
			);
			INSERT INTO %%[1]s.tickets_other VALUES (1, 'zz'), (2, 'A00')`,
			strings.Join(lower, ", "), strings.Join(upper, ", ")))

		f.requireDefaultAttachedWithoutAScan(t, "tickets", "tickets_other", `ALTER TABLE %[1]s.tickets
			ATTACH PARTITION tickets_other DEFAULT`)
	})
}

// A parent with no partition gives its DEFAULT partition an empty partition
// constraint, which the ATTACH proves without a scan whatever the table
// holds; the run's proof is the CHECK true.
func TestAttachPartitionOnlineAttachesTheOnlyPartitionAsDefault(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_all (
				day date
			);
			INSERT INTO %[1]s.events_all VALUES ('2027-01-01'), (NULL)`)

		rep, err := f.attachOnlineTo(t, "events", f.pool, `ALTER TABLE %[1]s.events
			ATTACH PARTITION events_all DEFAULT`, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, "DEFAULT", f.partitionBound(t, "events_all"))
		assert.Empty(t, f.proofConstraints(t, "events_all"))
	})
}

// A table holding a row of another partition's bound cannot be the DEFAULT
// partition: the proof's validation finds it, the proof stays NOT VALID on
// the table, refusing only rows the attach would refuse, and nothing is
// attached.
func TestAttachPartitionOnlineRefusesADefaultPartitionHoldingAnotherPartitionsRow(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `
			ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_default;
			INSERT INTO %[1]s.orders_default VALUES (9, '2026-05-01', 'eu', 1, 10)`)

		_, err := f.attachOnline(t, f.pool, `ALTER TABLE %[1]s.orders
			ATTACH PARTITION orders_default DEFAULT`, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, AttachProofViolationKind(attachProofBound), violation.Kind)
		assert.Empty(t, f.partitionBound(t, "orders_default"))
		assert.Len(t, f.proofConstraints(t, "orders_default"), 1)
	})
}

// A parent takes one DEFAULT partition. A second is refused before the run
// gives the table anything, in the dry run's admission too.
func TestAttachPartitionOnlineRefusesASecondDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `CREATE TABLE %[1]s.orders_more (
			id bigint,
			day date,
			region text,
			total int,
			customer_id bigint
		)`)
		attach := `ALTER TABLE %[1]s.orders ATTACH PARTITION orders_more DEFAULT`

		_, err := AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attach, f.schema), false)
		require.ErrorIs(t, err, ErrAttachPartitionTable)

		rep, err := f.attachOnline(t, f.pool, attach, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		f.requireNothingAdded(t, "orders_more")
	})
}

// A run that stopped before the parent's partitions changed left a proof
// rendered from the old partitions, under a name the new proof does not
// carry. It would refuse rows the DEFAULT partition now takes and outlive
// the attach, so the rerun drops it before it adds the new proof, and
// reports the drop.
func TestAttachPartitionOnlineDropsADefaultProofOfOtherPartitions(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `
			ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_default;
			ALTER TABLE %[1]s.orders_default ADD CONSTRAINT pgsprite_attach_bound_0123456789abcdef
				CHECK (day < '2030-01-01') NOT VALID`)

		rep := f.requireDefaultAttachedWithoutAScan(t, "orders", "orders_default", `ALTER TABLE %[1]s.orders
			ATTACH PARTITION orders_default DEFAULT`)
		assert.Contains(t, rep.Steps, AttachPartitionStep{
			Kind: AttachPartitionStepBoundProof, Name: "pgsprite_attach_bound_0123456789abcdef", Action: "dropped",
		})
		f.exec(t, `INSERT INTO %[1]s.orders VALUES (5, '2031-01-01', 'eu', 1, 10)`)
	})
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
		f.exec(t, `
			CREATE TABLE %[1]s.nums (
				n int
			) PARTITION BY RANGE (n);
			CREATE TABLE %[1]s.nums_low PARTITION OF %[1]s.nums
				FOR VALUES FROM (1) TO (10);
			CREATE TABLE %[1]s.nums_rest (
				n int
			);
			INSERT INTO %[1]s.nums_rest VALUES (50)`)
		attachSQL := fmt.Sprintf(`ALTER TABLE %[1]s.nums ATTACH PARTITION %[1]s.nums_rest DEFAULT`, f.schema)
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

		createBeforeTheLock := func(_ progress.Operation, sql string) {
			if sql == attachSQL {
				f.exec(t, `CREATE TABLE %[1]s.nums_high PARTITION OF %[1]s.nums
					FOR VALUES FROM (100) TO (200)`)
			}
		}
		_, err = attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, createBeforeTheLock)
		require.ErrorIs(t, err, errAttachProofsNotOfTheBound)
		assert.Empty(t, f.partitionBound(t, "nums_rest"))

		rep := f.requireDefaultAttachedWithoutAScan(t, "nums", "nums_rest", `ALTER TABLE %[1]s.nums
			ATTACH PARTITION nums_rest DEFAULT`)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepBoundProof, Name: target.bound.name(), Action: "dropped"})
	})
}

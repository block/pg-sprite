package executor

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partitionedAttachTarget is the target of attaching orders2028ById's
// orders_2028 to ordersAttachParent's orders, as the flow resolves it,
// without the DEFAULT partition, whose locks are not what these tests read.
func (f attachProofFixture) partitionedAttachTarget(t *testing.T) attachPartitionTarget {
	t.Helper()
	table := f.attachTable(t, "orders_2028")
	table.partitioned = true
	return attachPartitionTarget{
		parentOID:   f.parentOIDOf(t, "orders"),
		bound:       table.proof(attachProofBound, "day IS NOT NULL", ""),
		partitioned: true,
	}
}

// lockTables runs lockAttachTables for target in a transaction and returns
// the relations of the fixture's schema the transaction then holds
// ACCESS EXCLUSIVE on, or its error. The transaction is rolled back.
func (f attachProofFixture) lockTables(t *testing.T, target attachPartitionTarget) ([]string, error) {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context())))
	}()
	parent, err := attachParent(t.Context(), tx, target.parentOID)
	require.NoError(t, err)
	lockErr := lockAttachTables(t.Context(), tx, parent, target)
	if lockErr != nil {
		return nil, lockErr
	}
	rows, err := tx.Query(t.Context(), `
		SELECT c.relname
		FROM pg_catalog.pg_locks l
		JOIN pg_catalog.pg_class c ON c.oid = l.relation
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE l.pid = pg_catalog.pg_backend_pid()
		  AND l.mode = 'AccessExclusiveLock'
		  AND n.nspname = $1
		ORDER BY c.relname`, f.schema)
	require.NoError(t, err)
	locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return locked, nil
}

// The attach's lock step locks a partitioned table with every partition
// below it, the locks PostgreSQL's ATTACH takes on them anyway, so nothing
// can be created, attached, or detached in its tree between the step's
// read of the tree and the commit.
func TestLockAttachTablesLocksEveryPartitionOfAPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, orders2028ById)

		locked, err := f.lockTables(t, f.partitionedAttachTarget(t))
		require.NoError(t, err)
		assert.Equal(t, []string{"orders_2028", "orders_2028_high", "orders_2028_low"}, locked)
	})
}

// A partitioned table whose tree changed after the run resolved it into one
// the run refuses, here by a partition whose detach has not finished, is
// refused under the attach's locks, before the ATTACH runs.
func TestLockAttachTablesRefusesAPartitionedTableWhoseTreeChanged(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, orders2028ById)
		target := f.partitionedAttachTarget(t)
		// A DETACH PARTITION ... CONCURRENTLY stopped after its first
		// transaction leaves exactly this mark.
		f.exec(t, `UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
			WHERE inhrelid = '%[1]s.orders_2028_high'::regclass`)

		_, err := f.lockTables(t, target)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
	})
}

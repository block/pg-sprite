// White-box test for what a unique partitioned build reports when its table
// lock is lost after a partition's rows stopped it: the moment between the
// stop and the unwind cannot be reached on demand through the public entry
// point.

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
)

// The flow created orders_id_uq ON ONLY orders, and its build of orders_eu's
// index failed on two rows with the same (id, region), leaving that index
// invalid. Then the table lock's session is terminated. With the lock lost
// the data-fault unwind must not run, so both indexes stay; the error is
// invariant-violation and carries both, typed, with the statement that
// removes each, read back from the catalog.
func TestALostLockAfterADataFaultNamesWhatTheBuildLeftAndDropsNothing(t *testing.T) {
	f := newCancelLockFixture(t)
	f.exec(t, `
		INSERT INTO %s.orders (id, region) VALUES
		    (1, 'eu'),
		    (1, 'eu')`, f.schema)
	tree, err := listPartitionTree(t.Context(), f.pool, f.flow.target.tableOID)
	require.NoError(t, err)
	eu := node(t, tree, "orders_eu")
	leafName := derivedPartitionIndexName("orders_id_uq", eu.oid)
	buildSQL := fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY %s ON %s.orders_eu (id, region)",
		pgx.Identifier{leafName}.Sanitize(), pgx.Identifier{f.schema}.Sanitize())
	_, buildErr := buildIndexConcurrentlyOn(t.Context(), f.pool, buildSQL, ConcurrentBudget{Overall: time.Minute}, nil, eu.oid)
	require.Error(t, buildErr)
	f.flow.failedLeaf = &failedLeafBuild{node: eu, name: leafName, buildSQL: buildSQL, err: buildErr}
	stepErr := fmt.Errorf("build the index of partition %s: %w", eu.qualified(), buildErr)
	require.NotNil(t, f.flow.uniqueDataFault(stepErr), "the stop is a unique build's data fault")

	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders", dbconn.WithTableLockKeepalive(50*time.Millisecond))
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `SELECT pg_terminate_backend($1)`, lock.BackendPID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return lock.Err() != nil }, 10*time.Second, 20*time.Millisecond,
		"the keepalive must report the terminated lock session lost")

	// What runUnderParentLockThen does with a lost lock: the stop's
	// cleanup, then the lock-loss error over its result.
	afterStop := f.flow.afterStop(context.WithoutCancel(t.Context()), stepErr, nil, lock)
	err = f.flow.withLockLostLeftovers(t.Context(), lockLostError(lock.Err(), afterStop), stepErr)

	assert.Equal(t, CodeInvariantViolation, OutcomeCode(err))
	assert.ErrorIs(t, err, ErrInvariantViolation)
	assert.ErrorIs(t, err, dbconn.ErrTableLockLost)
	assert.NotErrorIs(t, err, buildErr, "the voided step's error never routes the outcome")
	lost, ok := errors.AsType[*PartitionedIndexLockLostError](err)
	require.True(t, ok, "the leftovers are typed: %v", err)
	assert.ErrorIs(t, lost.Step, buildErr, "the step's own error is kept on its field")
	assert.NoError(t, lost.ReadBack)
	assert.Equal(t, []PartitionedIndexLeftover{
		{Schema: f.schema, Index: "orders_id_uq", Table: "orders", OID: f.flow.createdParent.oid, Partitioned: true,
			Drop: "DROP INDEX " + pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize()},
		{Schema: f.schema, Index: leafName, Table: "orders_eu", OID: f.relationOID(t, leafName),
			Drop: "DROP INDEX CONCURRENTLY " + pgx.Identifier{f.schema, leafName}.Sanitize()},
	}, lost.Leftovers)
	assert.True(t, f.parentExists(t), "nothing is dropped without the lock")
	assert.NotZero(t, f.relationOID(t, leafName), "the failed build's invalid index stays too")
}

func (f cancelLockFixture) relationOID(t *testing.T, name string) uint32 {
	t.Helper()
	rel, found, err := relationByName(t.Context(), f.pool, f.schema, name)
	require.NoError(t, err)
	if !found {
		return 0
	}
	return rel.oid
}

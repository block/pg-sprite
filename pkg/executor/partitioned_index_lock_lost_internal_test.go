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
	"github.com/jackc/pgx/v5/pgxpool"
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

// A second run resumes the invalid orders_id_uq a first run left, so it did
// not create it, then loses its own lock. The parent is still the build's,
// invalid and in place, so the read-back names it.
func TestALostLockNamesTheParentIndexTheRunResumed(t *testing.T) {
	f := newCancelLockFixture(t)
	second := f.resumingFlow(t, f.pool)
	require.Zero(t, second.createdParent.oid, "the second run resumed the parent, it did not create it")

	lost := lostLockLeftovers(t, t.Context(), second)

	assert.NoError(t, lost.ReadBack)
	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// The build finished: orders_eu's index is attached under orders_id_uq,
// which makes the parent valid. A lock lost now names nothing, since a
// valid index finished its build and dropping it would undo the change.
func TestALostLockAfterTheBuildFinishedNamesNothing(t *testing.T) {
	f := newCancelLockFixture(t)
	f.exec(t, `
		CREATE UNIQUE INDEX orders_eu_id_uq ON %[1]s.orders_eu (id, region);
		ALTER INDEX %[1]s.orders_id_uq ATTACH PARTITION %[1]s.orders_eu_id_uq`, f.schema)

	lost := lostLockLeftovers(t, t.Context(), f.flow)

	assert.NoError(t, lost.ReadBack)
	assert.Empty(t, lost.Leftovers, "%+v", lost.Leftovers)
	assert.True(t, f.parentExists(t))
}

// The catalog cannot be read back, because the flow's pool is closed. Every
// candidate is listed, here the parent's index, and ReadBack says the list
// may name an index already gone.
func TestALostLockWhoseReadBackFailsListsEveryCandidate(t *testing.T) {
	f := newCancelLockFixture(t)
	pool, err := dbconn.NewPool(t.Context(), f.cfg)
	require.NoError(t, err)
	flow := f.resumingFlow(t, pool)
	pool.Close()

	lost := lostLockLeftovers(t, t.Context(), flow)

	assert.Error(t, lost.ReadBack)
	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// The caller's context has already ended when the lock is found lost. The
// read-back runs on a context detached from it, so the catalog is still
// read and the parent's index is named.
func TestALostLockReadsBackAfterTheCallersContextEnded(t *testing.T) {
	f := newCancelLockFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	lost := lostLockLeftovers(t, ctx, f.flow)

	assert.NoError(t, lost.ReadBack)
	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// orders_eu's build failed, and the index under its derived name is valid:
// it finished, so only the parent's index is named.
func TestALostLockDoesNotNameAValidPartitionIndex(t *testing.T) {
	f := newCancelLockFixture(t)
	leafName := f.failLeaf(t, ErrBuildLeftInvalidIndex)
	f.exec(t, `CREATE UNIQUE INDEX %s ON %s.orders_eu (id, region)`,
		pgx.Identifier{leafName}.Sanitize(), pgx.Identifier{f.schema}.Sanitize())

	lost := lostLockLeftovers(t, t.Context(), f.flow)

	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// The derived name of orders_eu's index is held by an invalid index on
// another table. It is not the build's, so only the parent's index is named.
func TestALostLockDoesNotNameAnIndexOnAnotherTable(t *testing.T) {
	f := newCancelLockFixture(t)
	leafName := f.failLeaf(t, ErrBuildLeftInvalidIndex)
	f.exec(t, `
		CREATE TABLE %[1]s.orders_archive (
		    id     bigint NOT NULL,
		    region text NOT NULL
		)`, f.schema)
	f.exec(t, `CREATE UNIQUE INDEX %s ON %s.orders_archive (id, region)`,
		pgx.Identifier{leafName}.Sanitize(), pgx.Identifier{f.schema}.Sanitize())
	f.invalidate(t, leafName)

	lost := lostLockLeftovers(t, t.Context(), f.flow)

	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// orders_eu's build failed and left an invalid index under its derived name,
// but the build could not prove that index its own: its cleanup ended on an
// unproven abandonment. The index is not named, so no DROP is offered for
// an index another session may be building.
func TestALostLockDoesNotNameAPartitionIndexTheBuildDidNotProveItsOwn(t *testing.T) {
	f := newCancelLockFixture(t)
	leafName := f.failLeaf(t, ErrAbandonmentUnproven)
	f.exec(t, `CREATE UNIQUE INDEX %s ON %s.orders_eu (id, region)`,
		pgx.Identifier{leafName}.Sanitize(), pgx.Identifier{f.schema}.Sanitize())
	f.invalidate(t, leafName)

	lost := lostLockLeftovers(t, t.Context(), f.flow)

	assert.Equal(t, []PartitionedIndexLeftover{f.parentLeftover()}, lost.Leftovers)
}

// lostLockLeftovers wraps a lost lock's error the way the build does and
// returns the typed error.
func lostLockLeftovers(t *testing.T, ctx context.Context, flow *partitionedIndexFlow) *PartitionedIndexLockLostError {
	t.Helper()
	err := flow.withLockLostLeftovers(ctx, lockLostError(errors.New("the lock session ended"), nil), nil)
	lost, ok := errors.AsType[*PartitionedIndexLockLostError](err)
	require.True(t, ok, "the leftovers are typed: %v", err)
	return lost
}

// resumingFlow is a second run of the fixture's build on pool, which finds
// the parent's index the first run created and resumes it.
func (f cancelLockFixture) resumingFlow(t *testing.T, pool *pgxpool.Pool) *partitionedIndexFlow {
	t.Helper()
	flow := newPartitionedIndexFlow(pool, f.flow.req, f.flow.sql, ConcurrentBudget{Overall: time.Minute}, nil, 0)
	require.NoError(t, flow.resolveTarget(t.Context()))
	require.NoError(t, flow.ensureParentIndex(t.Context()))
	return flow
}

// failLeaf records orders_eu's build as failed with an invalid index whose
// cleanup ended on cleanup, and returns the index's derived name.
func (f cancelLockFixture) failLeaf(t *testing.T, cleanup error) string {
	t.Helper()
	tree, err := listPartitionTree(t.Context(), f.pool, f.flow.target.tableOID)
	require.NoError(t, err)
	eu := node(t, tree, "orders_eu")
	name := derivedPartitionIndexName("orders_id_uq", eu.oid)
	f.flow.failedLeaf = &failedLeafBuild{node: eu, name: name, err: &InvalidIndexError{Schema: f.schema, Index: name, Cleanup: cleanup}}
	return name
}

// invalidate marks the index invalid, as a concurrent build that failed
// leaves it.
func (f cancelLockFixture) invalidate(t *testing.T, index string) {
	t.Helper()
	f.exec(t, `
		UPDATE pg_catalog.pg_index
		   SET indisvalid = false
		 WHERE indexrelid = '%s'::regclass`, pgx.Identifier{f.schema, index}.Sanitize())
}

// parentLeftover is the parent's ON ONLY index as a leftover.
func (f cancelLockFixture) parentLeftover() PartitionedIndexLeftover {
	return PartitionedIndexLeftover{
		Schema: f.schema, Index: "orders_id_uq", Table: "orders", OID: f.flow.createdParent.oid, Partitioned: true,
		Drop: "DROP INDEX " + pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize(),
	}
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

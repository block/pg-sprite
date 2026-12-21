// White-box tests for the table lock proof of the cleanup after a stop: the
// lock states the public entry point cannot reach on demand at the moment
// the cleanup runs.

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

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// cancelLockFixture is a unique build of orders_id_uq on the run fixture's
// orders whose flow has created the parent's ON ONLY index and nothing
// else, as a build stopped from outside before its first partition leaves
// it.
type cancelLockFixture struct {
	runFixture
	cfg  dbconn.Config
	flow *partitionedIndexFlow
}

func newCancelLockFixture(t *testing.T) cancelLockFixture {
	t.Helper()
	cfg := dbconn.Config{URL: testutil.StartPostgres(t)}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := runFixture{pool: pool, schema: testutil.NewSchema(t, pool)}
	f.exec(t, `
		CREATE TABLE %s.orders (
		    id     bigint NOT NULL,
		    region text NOT NULL
		) PARTITION BY LIST (region)`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders FOR VALUES IN ('eu')`, f.schema)
	sql := fmt.Sprintf("CREATE UNIQUE INDEX orders_id_uq ON %s.orders (id, region)", f.schema)
	req := partitionedIndexRequest{schema: f.schema, table: "orders", index: "orders_id_uq", unique: true}
	flow := newPartitionedIndexFlow(pool, req, sql, ConcurrentBudget{Overall: time.Minute}, nil, 0)
	require.NoError(t, flow.resolveTarget(t.Context()))
	require.NoError(t, flow.ensureParentIndex(t.Context()))
	require.NotZero(t, flow.createdParent.oid, "the flow created the parent's index")
	return cancelLockFixture{runFixture: f, cfg: cfg, flow: flow}
}

func (f cancelLockFixture) parentExists(t *testing.T) bool {
	t.Helper()
	_, found, err := relationByName(t.Context(), f.pool, f.schema, "orders_id_uq")
	require.NoError(t, err)
	return found
}

func (f cancelLockFixture) acquire(t *testing.T, table string, options ...dbconn.TableLockOption) *dbconn.TableLockSession {
	t.Helper()
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, table, options...)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })
	return lock
}

// The control: with the table's own lock held by its session, the cleanup
// after an outside cancel proves it in its transaction and drops the parent's
// index.
func TestCancelCleanupDropsUnderTheProvenTableLock(t *testing.T) {
	f := newCancelLockFixture(t)
	lock := f.acquire(t, "orders")

	err := f.flow.cancelCleanup(t.Context(), ErrCancelledExternally, nil, lock)

	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, []string{pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize()}, cancelled.Removed)
	assert.Empty(t, cancelled.Remaining)
	assert.Equal(t, CodeCancelledExternally, cancelled.Code())
	assert.False(t, f.parentExists(t))
}

// A session that holds some other lock is not the table's lock session: the
// in-transaction proof finds no holder of orders' lock, the transaction rolls
// back before any drop, and the parent's index stays, named with its DROP
// INDEX. An unprovable exclusion is an invariant violation (LK-1).
func TestCancelCleanupDropsNothingWhenItCannotProveTheTableLock(t *testing.T) {
	f := newCancelLockFixture(t)
	notTheTablesLock := f.acquire(t, "orders_eu")

	err := f.flow.cancelCleanup(t.Context(), ErrCancelledExternally, nil, notTheTablesLock)

	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](err)
	require.True(t, ok, "%v", err)
	parent := pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize()
	assert.Empty(t, cancelled.Removed)
	assert.Equal(t, []string{parent}, cancelled.Remaining)
	assert.ErrorIs(t, cancelled.Unwind, ErrInvariantViolation)
	assert.Equal(t, CodeInvariantViolation, cancelled.Code())
	assert.Contains(t, cancelled.Error(), "DROP INDEX "+parent)
	assert.True(t, f.parentExists(t))
}

// A lock its keepalive has reported lost runs no transaction at all: the
// cleanup names the parent's index with its DROP INDEX and leaves it.
func TestCancelCleanupDropsNothingOnceTheTableLockIsLost(t *testing.T) {
	f := newCancelLockFixture(t)
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders", dbconn.WithTableLockKeepalive(50*time.Millisecond))
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `SELECT pg_terminate_backend($1)`, lock.BackendPID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return lock.Err() != nil }, 10*time.Second, 20*time.Millisecond,
		"the keepalive must report the terminated lock session lost")

	err = f.flow.cancelCleanup(t.Context(), ErrCancelledExternally, nil, lock)

	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](err)
	require.True(t, ok, "%v", err)
	parent := pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize()
	assert.Empty(t, cancelled.Removed)
	assert.Equal(t, []string{parent}, cancelled.Remaining)
	assert.ErrorIs(t, cancelled.Unwind, ErrPartitionedIndexUnwindUnproven)
	assert.Contains(t, cancelled.Error(), "DROP INDEX "+parent)
	assert.True(t, f.parentExists(t))
}

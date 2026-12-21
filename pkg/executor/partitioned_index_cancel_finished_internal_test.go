package executor

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stop that lands after the last partition's index is attached, in the
// build's final settle or verify read, finds the parent's index valid: the
// build is finished. The cleanup keeps it, as it keeps any parent with an
// index attached under it, and names nothing to drop: DROP INDEX on it would
// drop the finished unique index and every partition's index with it.
func TestCancelCleanupKeepsTheParentOfAFinishedBuild(t *testing.T) {
	f := newCancelLockFixture(t)
	f.exec(t, `CREATE UNIQUE INDEX orders_id_uq_eu ON %s.orders_eu (id, region)`, f.schema)
	f.exec(t, `ALTER INDEX %[1]s.orders_id_uq ATTACH PARTITION %[1]s.orders_id_uq_eu`, f.schema)
	lock := f.acquire(t, "orders")

	err := f.flow.cancelCleanup(t.Context(), ErrCancelledExternally, nil, lock)

	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](err)
	require.True(t, ok, "%v", err)
	assert.Empty(t, cancelled.Removed)
	assert.Equal(t, []string{pgx.Identifier{f.schema, "orders_id_uq"}.Sanitize()}, cancelled.Kept)
	assert.Empty(t, cancelled.Remaining)
	assert.NoError(t, cancelled.Unwind)
	assert.Equal(t, CodeCancelledExternally, cancelled.Code())
	assert.True(t, f.parentExists(t))
}

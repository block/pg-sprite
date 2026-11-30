package migrate

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Another session holds orders' table lock, as a copy-and-swap run, a
// discard, a partitioned build, or a row security change does while it is
// at work on the table. The retype of qty passes its preflight and then
// asks for the lock, which is never waited for, so Run ends at once in a
// failed verdict coded table-lock-held, beside an error naming the holder,
// and the run creates nothing: no shadow table, no checkpoint row, and no
// write fence on the source, which keeps taking writes. A host retries the
// statement once the holder has ended.
func TestCopyAndSwapRefusedWhileAnotherSessionHoldsTheTableLock(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	holder, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })
	st, err := statement.ParseOne(f.inSchema(`ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), lockHeldBound)
	defer cancel()
	v, err := Run(ctx, f.pool, st, f.options())

	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "want the held lock's error, got %v", err)
	assert.Equal(t, holder.BackendPID(), held.Holder.PID, "the error names the session holding the lock")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	assert.Equal(t, verdict.CauseNone, v.Cause)
	assert.False(t, v.WritesBlocked, "no fence went on")
	assert.False(t, v.Abandoned, "there was nothing to abandon")

	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "the source is untouched")
	assert.Equal(t, []string{"orders", "orders_id_seq", "orders_pkey", "orders_qty_idx"}, f.relations(t),
		"no shadow table was built")
	f.assertNoCheckpointRow(t, "orders")
	var triggers int
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM pg_catalog.pg_trigger
		WHERE tgrelid = $1::regclass
		  AND NOT tgisinternal`, pgx.Identifier{f.schema, "orders"}.Sanitize()).Scan(&triggers))
	assert.Zero(t, triggers, "no write fence trigger is on the source")
	f.exec(t, `INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'during', 'sku1')`)
}

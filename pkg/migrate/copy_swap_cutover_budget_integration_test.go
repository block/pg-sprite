package migrate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// defaultCutoverWindow is how long a reader-blocked cutover lasts under
// the swap's default budget: five attempts of 3s and backoffs of 0.5s,
// 1s, 1.5s, and 2s between them.
const defaultCutoverWindow = 20 * time.Second

// A reader that holds the table through a quiesced run's cutover stops the
// run once a tightened cutover budget, two attempts of one second, runs
// out: each attempt waits its second outside the lock queue for the reader,
// requests no lock while the reader holds the table, and the run stops
// after the second attempt, about 2.5s after the cutover save, well inside
// the 20s the default budget would have waited. The verdict is a failure
// under the lock budget's code; the error names both attempts in a typed
// field and the reader the last one waited on. Nothing was swapped: the
// row stays at cutover and the source keeps its type, so the next run
// finishes the change once the reader is gone.
func TestCopyAndSwapCutoverStopsWithinATightenedBudget(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	reader := newHeldTx()
	t.Cleanup(func() { reader.release(t) })

	opts := f.options()
	opts.CopySwap.CutoverLockAttempts = 2
	opts.CopySwap.LockTimeout = time.Second
	var cutoverSaved time.Time
	opts.CopySwap.OnCheckpoint = func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseCutover {
			cutoverSaved = time.Now()
			reader.open(ctx, f, `SELECT count(*) FROM `+pgx.Identifier{cp.Schema, cp.Table}.Sanitize())
		}
		return nil
	}

	v, err := f.run(t, `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`, opts)
	stopped := time.Since(cutoverSaved)
	reader.wait(t)

	exhausted, ok := errors.AsType[*schemachange.LockRetriesExhaustedError](err)
	require.True(t, ok, "the run stops on its exhausted cutover attempts: %v", err)
	assert.Equal(t, 2, exhausted.Attempts, "the run made the two attempts its budget allows, not the default five")
	assert.ErrorIs(t, err, schemachange.ErrCutoverRolledBack)
	holder, ok := errors.AsType[*executor.LingeringHolderError](err)
	require.True(t, ok, "the last attempt ended on the reader, with no lock requested: %v", err)
	assert.Equal(t, f.schema+".orders", holder.Table)
	assert.Less(t, stopped, defaultCutoverWindow, "the run stopped inside the tightened window, not the default one")

	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	assert.True(t, v.WritesBlocked, "the run stopped after its fence went on, and the fence stands for the next run")
	store, err := checkpoint.NewStore(f.pool, checkpoint.Options{})
	require.NoError(t, err)
	cp, err := store.Inspect(t.Context(), f.schema, "orders")
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseCutover, cp.Phase, "the row stays at cutover for the next run to finish")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was swapped")
}

// A session that holds SHARE UPDATE EXCLUSIVE on the table through a
// quiesced run's cutover, as a VACUUM or another schema change would, is
// not a reader or writer, so the cutover does not wait it out before
// requesting its lock: each attempt's request queues behind it and the
// server cancels it at the run's one-second lock_timeout (SQLSTATE
// 55P03). Once the two attempts are spent the run stops under the same
// code a reader outlasting the wait gives, budget-lock-exceeded, the code
// a native step's lock wait reports too, with both attempts in the
// verdict. Nothing was swapped: the row stays at cutover and the fence
// stands, so the next run finishes the change once the holder is gone.
func TestCopyAndSwapCutoverWhoseLockRequestsTimeOutStopsOnTheLockBudget(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	holder := newHeldTx()
	t.Cleanup(func() { holder.release(t) })

	opts := f.options()
	opts.CopySwap.CutoverLockAttempts = 2
	opts.CopySwap.LockTimeout = time.Second
	opts.CopySwap.OnCheckpoint = func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseCutover {
			holder.open(ctx, f, `LOCK TABLE `+pgx.Identifier{cp.Schema, cp.Table}.Sanitize()+` IN SHARE UPDATE EXCLUSIVE MODE`)
		}
		return nil
	}

	v, err := f.run(t, `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`, opts)
	holder.wait(t)

	exhausted, ok := errors.AsType[*schemachange.LockRetriesExhaustedError](err)
	require.True(t, ok, "the run stops on its exhausted cutover attempts: %v", err)
	assert.Equal(t, 2, exhausted.Attempts)
	pgErr, ok := errors.AsType[*pgconn.PgError](exhausted.Last)
	require.True(t, ok, "the last attempt ended on the server's answer: %v", exhausted.Last)
	assert.Equal(t, "55P03", pgErr.Code, "the last attempt's lock request waited out lock_timeout")

	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	assert.Equal(t, 2, v.Attempts)
	assert.True(t, v.WritesBlocked, "the run stopped after its fence went on, and the fence stands for the next run")
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase, "the row stays at cutover for the next run to finish")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was swapped")
}

package migrate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// takeoverDeadline bounds how long the test waits for the server to end
// the run's lock session and for another session to take the lock.
const takeoverDeadline = 30 * time.Second

// A run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// loses its table lock mid-run: as it saves its first verifying row, the
// server ends its lock session (pg_terminate_backend) and another session
// takes the lock, as a second engine instance would. The run stops coded
// invariant-violation, since LK-1 no longer holds, and leaves its row and
// fence. Running the same statement again while the other holder lives is
// refused at acquisition, coded table-lock-held, and changes nothing; once
// the holder ends, the same statement resumes from the row to the executed
// verdict. That is the disposition a host follows after a lost lock: stop
// and have an operator decide which run continues, then run the statement
// again, which waits out a live holder rather than racing it.
func TestCopyAndSwapRunThatLostItsLockResumesOnceTheOtherHolderEnds(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	const alter = `ALTER TABLE {schema}.orders DROP COLUMN note`

	var other *dbconn.TableLockSession
	t.Cleanup(func() {
		if other != nil {
			assert.NoError(t, other.Release(context.WithoutCancel(t.Context())))
		}
	})
	takeOver := func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase != checkpoint.PhaseVerifying || other != nil {
			return nil
		}
		_, err := dbconn.AcquireTableLock(ctx, f.cfg, f.schema, "orders")
		held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
		require.True(t, ok, "the run holds its table lock: %v", err)
		var ended bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, held.Holder.PID).Scan(&ended))
		require.True(t, ended)
		require.Eventually(t, func() bool {
			s, err := dbconn.AcquireTableLock(ctx, f.cfg, f.schema, "orders")
			if err != nil {
				return false
			}
			other = s
			return true
		}, takeoverDeadline, 20*time.Millisecond, "another session must take the lock once the run's session ends")
		return nil
	}
	opts := f.options()
	opts.CopySwap.OnCheckpoint = takeOver

	v, err := f.run(t, alter, opts)
	require.Error(t, err)
	require.NotNil(t, other, "the run reached verifying and lost its lock")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeInvariantViolation), v.Code, v.Detail)
	assert.Contains(t, v.Detail, "resumes from the row")
	stopped := f.inspectRow(t)
	assert.True(t, f.hasColumn(t, "orders", "note"), "the source is untouched")

	opts.CopySwap.OnCheckpoint = nil
	v, err = f.run(t, alter, opts)
	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "while the other holder lives the rerun is refused at acquisition: %v", err)
	assert.Equal(t, other.BackendPID(), held.Holder.PID)
	assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	assert.Equal(t, stopped.Phase, f.inspectRow(t).Phase, "the refused rerun changed nothing")

	require.NoError(t, other.Release(t.Context()))
	other = nil
	v, err = f.run(t, alter, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.False(t, f.hasColumn(t, "orders", "note"))
	assert.EqualValues(t, 2500, f.rowCount(t, "orders"))
}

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
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// takeoverDeadline bounds how long the test waits for the server to end
// the run's lock session and for another session to take the lock.
const takeoverDeadline = 30 * time.Second

// A run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// loses its table lock mid-run: as it saves a row in the phase under test,
// the server ends its lock session (pg_terminate_backend) and another
// session takes the lock, as a second engine instance would. The stop
// takes one of two shapes, depending on which guard notices first:
//
//   - a working transaction in schemachange notices (the copying and
//     cutover saves): a refused verdict, cause shadow-lock-held-elsewhere,
//     class environmental, and no error;
//   - the verifier notices (the verifying save): a failed verdict coded
//     invariant-violation, with the error.
//
// Either way the source is untouched and the row and fence stay. Running
// the same statement again while the other holder lives is refused at
// acquisition, coded table-lock-held, and leaves the row exactly as it
// was. Once the holder ends, the same statement resumes from the row, not
// from the start, to the executed verdict. That is the disposition a host
// follows after a lost lock: stop and have an operator decide which run
// continues, then run the statement again, which waits out a live holder
// rather than racing it.
func TestCopyAndSwapRunThatLostItsLockResumesOnceTheOtherHolderEnds(t *testing.T) {
	for _, c := range []struct {
		lostAt checkpoint.Phase
		// refused is true when the stop is the refused shape; false when it
		// is the failed shape coded invariant-violation.
		refused bool
		// resumedAt is the first phase the resuming run saves.
		resumedAt checkpoint.Phase
	}{
		{lostAt: checkpoint.PhaseCopying, refused: true, resumedAt: checkpoint.PhaseCopying},
		{lostAt: checkpoint.PhaseVerifying, refused: false, resumedAt: checkpoint.PhaseCutover},
		{lostAt: checkpoint.PhaseCutover, refused: true, resumedAt: checkpoint.PhaseDone},
	} {
		t.Run(c.lostAt.String(), func(t *testing.T) {
			f := newCopySwapFixture(t)
			f.createOrders(t)
			const alter = `ALTER TABLE {schema}.orders DROP COLUMN note`

			var other *dbconn.TableLockSession
			t.Cleanup(func() {
				if other != nil {
					assert.NoError(t, other.Release(context.WithoutCancel(t.Context())))
				}
			})
			opts := f.options()
			opts.CopySwap.OnCheckpoint = func(ctx context.Context, cp checkpoint.Checkpoint) error {
				if cp.Phase != c.lostAt || other != nil {
					return nil
				}
				other = f.takeOverLock(t, ctx)
				return nil
			}

			v, err := f.run(t, alter, opts)
			require.NotNil(t, other, "the run reached %s and lost its lock", c.lostAt)
			if c.refused {
				require.NoError(t, err)
				assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
				assert.Equal(t, verdict.Cause(schemachange.CauseLockHeldElsewhere), v.Cause)
				assert.Equal(t, verdict.ClassEnvironmental, v.Class)
				assert.Empty(t, v.Code)
			} else {
				require.Error(t, err)
				assert.ErrorIs(t, err, dbconn.ErrInvariantViolation)
				assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
				assert.Equal(t, string(executor.CodeInvariantViolation), v.Code, v.Detail)
			}
			stopped := f.inspectRow(t)
			assert.True(t, f.hasColumn(t, "orders", "note"), "the source is untouched")

			opts.CopySwap.OnCheckpoint = nil
			v, err = f.run(t, alter, opts)
			held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
			require.True(t, ok, "while the other holder lives the rerun is refused at acquisition: %v", err)
			assert.Equal(t, other.BackendPID(), held.Holder.PID)
			assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
			assert.Equal(t, stopped, f.inspectRow(t), "the refused rerun left the row as it was")
			assert.True(t, f.hasColumn(t, "orders", "note"), "the refused rerun left the source as it was")

			require.NoError(t, other.Release(t.Context()))
			other = nil
			var saved []checkpoint.Phase
			opts.CopySwap.OnCheckpoint = func(_ context.Context, cp checkpoint.Checkpoint) error {
				saved = append(saved, cp.Phase)
				return nil
			}
			v, err = f.run(t, alter, opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
			require.NotEmpty(t, saved)
			assert.Equal(t, c.resumedAt, saved[0], "the rerun resumes from the row: %v", saved)
			assert.False(t, f.hasColumn(t, "orders", "note"))
			assert.EqualValues(t, 2500, f.rowCount(t, "orders"))
		})
	}
}

// takeOverLock ends the run's table lock session with pg_terminate_backend
// and takes the same lock in a session of its own, which it returns.
func (f copySwapFixture) takeOverLock(t *testing.T, ctx context.Context) *dbconn.TableLockSession {
	t.Helper()
	_, err := dbconn.AcquireTableLock(ctx, f.cfg, f.schema, "orders")
	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "the run holds its table lock: %v", err)
	var ended bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, held.Holder.PID).Scan(&ended))
	require.True(t, ended)
	var other *dbconn.TableLockSession
	require.Eventually(t, func() bool {
		s, err := dbconn.AcquireTableLock(ctx, f.cfg, f.schema, "orders")
		if err != nil {
			return false
		}
		other = s
		return true
	}, takeoverDeadline, 20*time.Millisecond, "another session must take the lock once the run's session ends")
	return other
}

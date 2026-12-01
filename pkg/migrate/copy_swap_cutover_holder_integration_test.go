package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here hold the table with a reader through the whole of a
// copy-and-swap run's cutover and read the verdict the front door gives.
// The cutover waits outside the lock queue while a reader or writer holds
// the table, and a holder that outlasts every attempt stops the run with
// the lock budget's code, budget-lock-exceeded, not execution-failed: a
// host branches on the code, and this one says the run stopped on a
// transaction it can end, so the same statement resumes once it has. The
// live run takes the cutover's default budget — five attempts, each waiting
// up to the three-second lock timeout, with backoffs between them — so its
// stop takes about twenty seconds. The blocked-writes run takes two
// attempts, so the attempts its verdict reports are the budget it was
// given, not the default.

// cutoverHolderAlter is the change every test here runs: a scale change
// rewrites every amount, so the planner routes it to copy-and-swap.
const cutoverHolderAlter = `ALTER TABLE %s ALTER COLUMN amount TYPE numeric(14,4)`

// cutoverReader is a transaction on a connection of its own that holds
// ACCESS SHARE on the workload table from the run's verifying save until
// released, as a long report would.
type cutoverReader struct {
	pid     uint32
	release func()
}

// openAtVerifying returns an OnCheckpoint hook that opens the reader at
// the run's verifying save, after the copy and before the cutover, so the
// reader holds the table through the cutover's whole wait.
func (r *cutoverReader) openAtVerifying(t *testing.T, f liveFixture) func(context.Context, checkpoint.Checkpoint) error {
	return func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase != checkpoint.PhaseVerifying || r.release != nil {
			return nil
		}
		conn, err := pgx.Connect(ctx, f.url)
		if err != nil {
			return fmt.Errorf("connect the reader: %w", err)
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return errors.Join(fmt.Errorf("begin the reader: %w", err), conn.Close(ctx))
		}
		if err := tx.QueryRow(ctx, `
			SELECT pg_backend_pid()
			FROM `+f.table.Qualified()+`
			LIMIT 1`).Scan(&r.pid); err != nil {
			return errors.Join(fmt.Errorf("read under the reader: %w", err), conn.Close(ctx))
		}
		released := false
		r.release = func() {
			if released {
				return
			}
			released = true
			ctx := context.WithoutCancel(t.Context())
			assert.NoError(t, tx.Rollback(ctx))
			assert.NoError(t, conn.Close(ctx))
		}
		t.Cleanup(r.release)
		return nil
	}
}

// runBounded runs st under a deadline of its own, so a cutover wait that
// never ends fails here, naming the run, rather than at the package's
// deadline. The cutover's default budget stops the run in about twenty
// seconds.
func runBounded(t *testing.T, f liveFixture, st statement.Statement, opts migrate.Options) (verdict.Verdict, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	v, err := migrate.Run(ctx, f.pool, st, opts)
	require.NoError(t, ctx.Err(), "the cutover's lock budget ends the run, not the test's deadline")
	return v, err
}

// assertStoppedOnTheReader holds a stopped run's verdict and error to the
// lock budget's contract: a failure carrying budget-lock-exceeded and no
// cause, since a failed verdict carries a cause only for slot lag, and the
// typed holder that names the reader's backend and the table it held, idle
// in its transaction, seen holding for more than a second of the wait.
func assertStoppedOnTheReader(t *testing.T, f liveFixture, reader *cutoverReader, v verdict.Verdict, err error) {
	t.Helper()
	require.Error(t, err)
	require.NotNil(t, reader.release, "the run reached its verifying save and the reader opened")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code, "%s", v.Detail)
	assert.Equal(t, verdict.CauseNone, v.Cause, "a host branches on the code of a failed verdict")
	var holder *executor.LingeringHolderError
	require.ErrorAs(t, err, &holder, "the stop names the transaction that held the table")
	assert.Equal(t, reader.pid, holder.PID)
	assert.Equal(t, f.table.Schema+"."+f.table.Table, holder.Table)
	assert.Equal(t, "idle in transaction", holder.State)
	assert.Greater(t, holder.Watched, time.Second, "the wait ran while the reader held the table")
}

// A blocked-writes run of
//
//	ALTER TABLE workload ALTER COLUMN amount TYPE numeric(14,4)
//
// whose source a reader holds through both of its two cutover attempts
// stops with budget-lock-exceeded, naming the reader's backend, and its
// verdict's attempts says both ran. The quiesced run
// writes its row to cutover before it swaps, and every attempt rolled
// back, so the row stays in cutover, amount keeps its type, and the fence
// stays on the source: the verdict says writes are blocked, and an insert
// is refused with SQLSTATE 55006 (object_not_in_prerequisite_state). Once
// the reader has gone the same statement resumes from the row — the run
// reads the swap as not committed, verifies, and swaps — the live table
// holds the source's rows under the new scale, and it takes writes again.
func TestRunCopySwapBlockWritesCutoverOutlastedByAReaderStopsOnTheLockBudget(t *testing.T) {
	shape := testutil.WorkloadShape{}
	f := newLiveFixture(t, shape)
	st := parseOne(t, fmt.Sprintf(cutoverHolderAlter, f.table.Qualified()))
	quiesced := f.options()
	quiesced.CopySwap.BlockWrites = f.table.Schema + "." + f.table.Table

	var reader cutoverReader
	first := quiesced
	first.CopySwap.CutoverLockAttempts = 2
	first.CopySwap.OnCheckpoint = reader.openAtVerifying(t, f)
	v, err := runBounded(t, f, st, first)

	assertStoppedOnTheReader(t, f, &reader, v, err)
	assert.ErrorIs(t, err, schemachange.ErrLockRetriesExhausted, "every attempt ended on the reader")
	assert.Equal(t, 2, v.Attempts, "the verdict reports the two attempts the run's budget allowed")
	assert.ErrorIs(t, err, schemachange.ErrCutoverRolledBack, "the source stayed live")
	assert.True(t, v.WritesBlocked, "the fence stays on the source while the run is stopped")
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase, "the row stays where the run stopped, for the resume")
	assert.Equal(t, "numeric(12,2)", f.amountType(t), "no swap committed")
	_, err = f.pool.Exec(t.Context(), `
		INSERT INTO `+f.table.Qualified()+` (uniq, amount, label)
		VALUES (-1, 1, 'while stopped')`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the fence refuses the write")
	assert.Equal(t, schemachange.WriteFenceSQLState, pgErr.Code)

	reader.release()
	v, err = migrate.Run(t.Context(), f.pool, st, quiesced)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.True(t, v.WritesBlocked, "an executed blocked-writes run refused writes until its swap")
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t).Phase)
	f.assertZeroDiff(t, shape, cutoverHolderAlter)
	f.exec(t, `
		INSERT INTO `+f.table.Qualified()+` (uniq, amount, label)
		VALUES (-1, 1, 'after the swap')`)
}

// A live run of
//
//	ALTER TABLE workload ALTER COLUMN amount TYPE numeric(14,4)
//
// whose source a reader holds for longer than the cutover's attempts and
// backoffs would last stops before its row says cutover, with
// budget-lock-exceeded naming the reader's backend. Nothing was swapped,
// the table kept taking writes, and the row stays in verifying with its
// replication slot in place, so once the reader has gone the same
// statement resumes from the slot and swaps.
func TestRunCopySwapLiveCutoverOutlastedByAReaderStopsOnTheLockBudget(t *testing.T) {
	shape := testutil.WorkloadShape{}
	f := newLiveFixture(t, shape)
	st := parseOne(t, fmt.Sprintf(cutoverHolderAlter, f.table.Qualified()))

	var reader cutoverReader
	first := f.options()
	first.CopySwap.OnCheckpoint = reader.openAtVerifying(t, f)
	v, err := runBounded(t, f, st, first)

	assertStoppedOnTheReader(t, f, &reader, v, err)
	assert.NotErrorIs(t, err, schemachange.ErrCutoverRolledBack, "the run stopped before any swap attempt")
	assert.Zero(t, v.Attempts, "no swap attempt ran, so the verdict reports none")
	assert.False(t, v.WritesBlocked, "a live run holds no fence")
	row := f.inspectRow(t)
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase, "the run stopped before its row said cutover")
	require.NotEmpty(t, row.SlotName)
	_, found, err := decode.InspectSlot(t.Context(), f.pool, row.SlotName)
	require.NoError(t, err)
	assert.True(t, found, "the slot is kept for the resume")
	assert.Equal(t, "numeric(12,2)", f.amountType(t), "no swap committed")

	reader.release()
	v, err = migrate.Run(t.Context(), f.pool, st, f.options())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t).Phase)
	_, found, err = decode.InspectSlot(t.Context(), f.pool, row.SlotName)
	require.NoError(t, err)
	assert.False(t, found, "the slot is dropped once the swap has committed")
	f.assertZeroDiff(t, shape, cutoverHolderAlter)
}

// amountType is the workload table's amount column type as the catalog
// formats it.
func (f liveFixture) amountType(t *testing.T) string {
	t.Helper()
	var typ string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT format_type(atttypid, atttypmod)
		FROM pg_attribute
		WHERE attrelid = $1::regclass
			AND attname = 'amount'`, f.table.Qualified()).Scan(&typ))
	return typ
}

package migrate

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here hold a table with a reader left idle in its transaction,
// as a report left open would, past a step's or a copy-and-swap cutover's
// wait outside the lock queue, and read the holder back from the verdict's
// lock_holder: its backend and the application_name the reader set.

// lockHolderApplication is the application_name the tests' readers set.
const lockHolderApplication = "nightly-report"

// heldReader is a reader holdReader opened: its backend and the func that
// ends its transaction.
type heldReader struct {
	pid     uint32
	release func()
}

// holdReader opens a transaction on a connection of its own that reads
// table under lockHolderApplication and stays open, idle in transaction,
// holding ACCESS SHARE until released.
func (f copySwapFixture) holdReader(t *testing.T, table string) heldReader {
	t.Helper()
	return f.holdTransaction(t, `
		SELECT pg_backend_pid()
		FROM `+pgx.Identifier{f.schema, table}.Sanitize()+`
		LIMIT 1`)
}

// holdWriter is holdReader for a transaction that has updated a row of
// table, so it holds ROW EXCLUSIVE, which a foreign key to the table waits
// on and a read does not.
func (f copySwapFixture) holdWriter(t *testing.T, table string) heldReader {
	t.Helper()
	return f.holdTransaction(t, `
		WITH touched AS (
			UPDATE `+pgx.Identifier{f.schema, table}.Sanitize()+`
			SET note = note
			WHERE id = 1
			RETURNING id
		)
		SELECT pg_backend_pid()
		FROM touched`)
}

// holdTransaction opens a transaction on a connection of its own under
// lockHolderApplication, runs pidQuery, which returns the backend's PID,
// and leaves the transaction open, idle, until released.
func (f copySwapFixture) holdTransaction(t *testing.T, pidQuery string) heldReader {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), f.cfg.URL)
	require.NoError(t, err)
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SET LOCAL application_name = '`+lockHolderApplication+`'`)
	require.NoError(t, err)
	var pid uint32
	require.NoError(t, tx.QueryRow(t.Context(), pidQuery).Scan(&pid))
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		ctx := context.WithoutCancel(t.Context())
		assert.NoError(t, tx.Rollback(ctx))
		assert.NoError(t, conn.Close(ctx))
	}
	t.Cleanup(release)
	return heldReader{pid: pid, release: release}
}

// runThroughFrontDoor drives sql, with every {schema} substituted, through
// Run.
func (f copySwapFixture) runThroughFrontDoor(t *testing.T, sql string, opts Options) (verdict.Verdict, error) {
	t.Helper()
	st, err := statement.ParseOne(f.inSchema(sql))
	require.NoError(t, err)
	return Run(t.Context(), f.pool, st, opts)
}

// assertLockHolder checks that v names reader as the session that held
// table, and that its JSON carries the same holder under lock_holder.
func (f copySwapFixture) assertLockHolder(t *testing.T, v verdict.Verdict, reader heldReader, table string) {
	t.Helper()
	require.NotNil(t, v.LockHolder, "the verdict names the holder")
	assert.Equal(t, reader.pid, v.LockHolder.PID)
	assert.Equal(t, f.schema+"."+table, v.LockHolder.Table)
	assert.Equal(t, lockHolderApplication, v.LockHolder.ApplicationName)
	assert.Equal(t, "idle in transaction", v.LockHolder.State, "the reader sits in its open transaction between queries")
	assert.Positive(t, v.LockHolder.Held)
	assert.GreaterOrEqual(t, v.LockHolder.TransactionAge, v.LockHolder.Held, "its transaction opened before the wait saw it")

	js, err := v.JSON()
	require.NoError(t, err)
	var got struct {
		LockHolder map[string]any `json:"lock_holder"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, float64(reader.pid), got.LockHolder["pid"])
	assert.Equal(t, lockHolderApplication, got.LockHolder["application_name"])
}

// shortHolderWait is the native steps' wait outside the lock queue here:
// long enough for the wait's two reads of pg_locks, short enough to keep
// the tests quick.
const shortHolderWait = time.Second

// ADD COLUMN runs as written, and a reader that holds the table for the
// whole wait outside the lock queue ends it before it requests its lock:
// a lock budget refusal whose lock_holder names the reader's backend and
// application. Once the reader has gone the same statement commits, and
// that verdict names no holder.
func TestRunNamesTheReaderThatOutlastedANativeStepsWait(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = shortHolderWait
	reader := f.holdReader(t, "orders")

	v, err := f.runThroughFrontDoor(t, `ALTER TABLE {schema}.orders ADD COLUMN coupon_code text`, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonBudgetExceeded, v.Reason)
	assert.Equal(t, verdict.CauseLockBudget, v.Cause)
	f.assertLockHolder(t, v, reader, "orders")
	assert.False(t, f.hasColumn(t, "orders", "coupon_code"), "nothing was executed")

	reader.release()
	v, err = f.runThroughFrontDoor(t, `ALTER TABLE {schema}.orders ADD COLUMN coupon_code text`, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Nil(t, v.LockHolder, "no holder outlasted the wait")
	js, err := v.JSON()
	require.NoError(t, err)
	assert.NotContains(t, js, "lock_holder")
}

// SET NOT NULL runs as a safer sequence whose first step adds a NOT VALID
// CHECK under a brief ACCESS EXCLUSIVE lock. A reader that outlasts that
// step's wait outside the lock queue fails the sequence at step 1 with the
// lock budget's code, and the failed verdict's lock_holder names the
// reader.
func TestRunNamesTheReaderThatOutlastedASaferSequenceStepsWait(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = shortHolderWait
	reader := f.holdReader(t, "orders")

	v, err := f.runThroughFrontDoor(t, `ALTER TABLE {schema}.orders ALTER COLUMN note SET NOT NULL`, opts)
	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	assert.Equal(t, 1, v.FailedStep)
	assert.Empty(t, v.ExecutedSQL, "nothing committed")
	f.assertLockHolder(t, v, reader, "orders")
}

// A desired-state create of
//
//	CREATE TABLE order_notes (
//		id       bigint PRIMARY KEY,
//		order_id bigint REFERENCES orders (id)
//	)
//
// takes SHARE ROW EXCLUSIVE on orders for its foreign key, so it waits
// outside the lock queue for a transaction that has written to orders. A
// writer that outlasts the wait fails the create before it requests the
// lock: the failed verdict's lock_holder names the writer, its detail
// says the step was not attempted, and order_notes was not created.
func TestRunDesiredNamesTheWriterThatOutlastedACreatesForeignKeyWait(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	opts := DefaultOptions()
	opts.Retry.HolderWait = shortHolderWait
	writer := f.holdWriter(t, "orders")
	desired, err := statement.ParseDesired(`
		CREATE TABLE order_notes (
			id       bigint PRIMARY KEY,
			order_id bigint REFERENCES orders (id)
		);`)
	require.NoError(t, err)

	res, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: desired}, opts)
	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	v := res.Verdicts[0]
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	f.assertLockHolder(t, v, writer, "orders")
	assert.Contains(t, v.Detail, "the step was not attempted")
	var created bool
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT to_regclass($1) IS NOT NULL`, f.schema+".order_notes").Scan(&created))
	assert.False(t, created, "nothing was created")
}

// A reader that holds the source when a copy-and-swap run that blocked
// writes reaches its cutover, and outlasts every attempt's wait outside
// the lock queue, stops the run before its swap requests a lock: a failed
// verdict with the lock budget's code whose lock_holder names the
// reader. The reader is opened at the run's verifying save, after the
// copy and before the swap.
func TestRunNamesTheReaderThatOutlastedACopySwapCutover(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	opts := f.options()
	var reader heldReader
	opts.CopySwap.OnCheckpoint = func(_ context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseVerifying && reader.release == nil {
			reader = f.holdReader(t, "orders")
		}
		return nil
	}

	v, err := f.runThroughFrontDoor(t, `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`, opts)
	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	require.NotNil(t, reader.release, "the run reached its verifying save")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	f.assertLockHolder(t, v, reader, "orders")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was swapped")
}

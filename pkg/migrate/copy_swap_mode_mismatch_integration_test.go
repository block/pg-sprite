package migrate

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// newDecodingCopySwapFixture is newCopySwapFixture on a server with logical
// decoding, so the same table can be run either way: live, through a
// replication slot, or with its writes blocked.
func newDecodingCopySwapFixture(t *testing.T) copySwapFixture {
	t.Helper()
	return newCopySwapFixtureOn(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
}

// newCopySwapFixtureOn is newCopySwapFixture on a database of its own on
// the server at serverURL.
func newCopySwapFixtureOn(t *testing.T, serverURL string) copySwapFixture {
	t.Helper()
	url := testutil.NewDatabase(t, serverURL)
	cfg := dbconn.Config{URL: url, MaxConnsFloor: CopySwapMinConns(copier.Options{})}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return copySwapFixture{cfg: cfg, pool: pool, schema: testutil.NewSchema(t, pool)}
}

// stopMidCopy runs alter under opts with a copy sized to outlast many
// checkpoint saves, and stops it, as a killed run stops, at the first save
// the copy makes while it is still running: the shadow, the checkpoint row
// in copying, and the run's hold on the source — its write fence, or its
// replication slot — are left standing, and nothing takes them back.
func (f copySwapFixture) stopMidCopy(t *testing.T, alter string, opts Options) {
	t.Helper()
	opts.CopySwap.CheckpointInterval = time.Millisecond
	opts.CopySwap.Copier = copier.Options{
		Workers: 1,
		Chunker: copier.ChunkerOptions{InitialRows: 10, MinRows: 10, MaxRows: 10},
	}
	opts.CopySwap.OnCheckpoint = func(_ context.Context, cp checkpoint.Checkpoint) error {
		if midCopy(cp) {
			return errHostStopped
		}
		return nil
	}
	_, err := f.run(t, alter, opts)
	require.ErrorIs(t, err, errHostStopped, "a save landed while the copy was still running")
	require.Equal(t, checkpoint.PhaseCopying, f.inspectRow(t).Phase)
}

// A --block-writes run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped mid-copy leaves its write fence on orders, and the fence is right
// to stay: it is what keeps the shadow a true copy. The application's write
// is refused with SQLSTATE 55006 and a hint that names the table and both
// ways out: the same migrate with --block-writes, or pg-sprite discard.
// Running the statement again without --block-writes cannot continue the
// stopped run — a live run streams writes the fenced run never captured —
// so it is refused as resume-mode-mismatch, an environmental refusal, not
// as an engine invariant violation; the verdict says the table's writes are
// still blocked and names the flag to add and the discard command. The
// refusal writes nothing, and the advice works: the run with
// --block-writes finishes the change and the table takes writes again.
func TestBlockWritesRunStoppedMidCopyNamesTheWayOut(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	const alter = `
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`
	f.stopMidCopy(t, alter, f.options())

	_, err := f.pool.Exec(t.Context(), f.inSchema(`
		INSERT INTO {schema}.orders (qty, note, sku)
		VALUES (1, 'while stopped', 'sku1')`))
	var refused *pgconn.PgError
	require.True(t, errors.As(err, &refused), "the fenced table refuses the write: %v", err)
	assert.Equal(t, schemachange.WriteFenceSQLState, refused.Code)
	table := f.schema + ".orders"
	assert.Equal(t, fmt.Sprintf("A pg-sprite copy-and-swap blocks writes to %[1]s until the run finishes, and the block stays when the run stops or is killed. "+
		"If no run is in progress, finish it by running the same pg-sprite migrate again with --block-writes %[1]s, or abandon it with pg-sprite discard %[1]s.", table),
		refused.Hint)

	live := f.options()
	live.CopySwap.BlockWrites = ""
	v, err := f.run(t, alter, live)
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), v.Cause)
	assert.True(t, v.WritesBlocked, "the stopped run's fence still refuses every write")
	assert.Equal(t, fmt.Sprintf("a copy-and-swap run of this statement on %[1]s stopped with the table's writes blocked, "+
		"and this run would stream writes through a replication slot instead, so it cannot continue that run; "+
		"finish the stopped run by running this statement with migrate --alter, --copy-and-swap, and --block-writes %[1]s "+
		"(migrate.Run with CopySwapOptions.BlockWrites; desired-state execution takes no block-writes acknowledgement), "+
		"or abandon it with pg-sprite discard %[1]s (schemachange.Runner.Discard); "+
		"until then the source stays fenced and every application write to it fails with SQLSTATE 55006; nothing was executed", table),
		v.Detail, "the detail names the flag to add and the command that abandons the run")
	assert.Equal(t, checkpoint.PhaseCopying, f.inspectRow(t).Phase, "the refused run leaves the row as it found it")
	var slots int
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_replication_slots WHERE database = current_database()`).Scan(&slots))
	assert.Zero(t, slots, "the refused live run made no slot")

	v, err = f.run(t, alter, f.options())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
	f.exec(t, `
		INSERT INTO {schema}.orders (qty, note, sku)
		VALUES (1, 'after the swap', 'sku1')`)
	assert.EqualValues(t, 2501, f.rowCount(t, "orders"))
}

// The reverse: a live run of the same retype stopped mid-copy leaves its
// replication slot and no fence. Running the statement again with
// --block-writes cannot continue it — the fenced run has no stream to
// replay the writes the live run's slot carries — so it is refused as
// resume-mode-mismatch too, naming the way out: the same command without
// --block-writes, or pg-sprite discard. The verdict does not report the
// table's writes blocked, since nothing fenced it, and the table still
// takes writes; the slot is left for the live run.
func TestLiveRunStoppedMidCopyIsNotContinuedByABlockWritesRun(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	const alter = `
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`
	live := f.options()
	live.CopySwap.BlockWrites = ""
	f.stopMidCopy(t, alter, live)

	v, err := f.run(t, alter, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), v.Cause)
	assert.False(t, v.WritesBlocked, "a live run fences nothing")
	assert.Contains(t, v.Detail, "without --block-writes")
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	f.exec(t, `
		INSERT INTO {schema}.orders (qty, note, sku)
		VALUES (1, 'while stopped', 'sku1')`)
	row := f.inspectRow(t)
	assert.Equal(t, checkpoint.PhaseCopying, row.Phase, "the refused run leaves the row as it found it")
	_, found, err := decode.InspectSlot(t.Context(), f.pool, row.SlotName)
	require.NoError(t, err)
	assert.True(t, found, "the live run's slot is left for the live run to resume")
}

// runFront runs alter through the imperative front door, Run, with every
// {schema} substituted.
func (f copySwapFixture) runFront(t *testing.T, alter string, opts Options) (verdict.Verdict, error) {
	t.Helper()
	st, err := statement.ParseOne(f.inSchema(alter))
	require.NoError(t, err)
	return Run(t.Context(), f.pool, st, opts)
}

// A --block-writes run is the one that works on a server without logical
// decoding, so that is where one is most often stopped. Running
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// again there without --block-writes is answered with the stopped run's
// way out — resume-mode-mismatch, naming the flag and pg-sprite discard —
// not with the wal_level the live route's preflight would ask for, which
// would point away from the way out while the fence stands.
func TestBlockWritesRunStoppedWithoutLogicalDecodingNamesTheWayOutFirst(t *testing.T) {
	f := newCopySwapFixtureOn(t, testutil.StartPostgresWithSettings(t, "wal_level=replica"))
	f.createOrders(t)
	const alter = `
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`
	f.stopMidCopy(t, alter, f.options())

	live := f.options()
	live.CopySwap.BlockWrites = ""
	v, err := f.runFront(t, alter, live)
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), v.Cause,
		"the stopped run's way out answers before the live route's wal_level check")
	assert.True(t, v.WritesBlocked, "the stopped run's fence still refuses every write")
	assert.Contains(t, v.Detail, "--block-writes "+f.schema+".orders")
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.Equal(t, checkpoint.PhaseCopying, f.inspectRow(t).Phase, "the refused run leaves the row as it found it")

	v, err = f.runFront(t, alter, f.options())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
}

// A statement other than the stopped one never reaches the stopped run:
// with a --block-writes run of the retype stopped mid-copy,
//
//	ALTER TABLE orders ADD COLUMN extra integer
//
// is refused copy-and-swap-run-stopped. The refusal says the table is
// still fenced, and names the stopped statement's flag and the discard
// command, so following it does not land on a second refusal for the
// missing --block-writes.
func TestOtherStatementOverAStoppedBlockWritesRunNamesTheFlagAndTheFence(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	f.stopMidCopy(t, `
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`, f.options())

	v, err := f.runFront(t, `
		ALTER TABLE {schema}.orders
			ADD COLUMN extra integer`, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, v.Cause)
	assert.True(t, v.WritesBlocked, "the stopped run's fence still refuses every write")
	assert.Contains(t, v.Detail, "run the stopped statement again with migrate --alter, --copy-and-swap, and --block-writes "+f.schema+".orders")
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.Contains(t, v.Detail, "until then the source stays fenced")
	assert.False(t, f.hasColumn(t, "orders", "extra"), "nothing was executed")
}

package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// assertForecastsTheRunsRefusal checks that the dry run's forecast is the
// refusal the run gave, by the fields a host routes on and by the remedy
// the detail gives, such as the DROP TABLE that ends a rollback window.
// The run's detail also names the run and what it holds on the source
// after it stops, which the dry run, having stopped nothing, does not, so
// the forecast's detail is contained in the run's rather than equal to it.
func assertForecastsTheRunsRefusal(t *testing.T, applied, forecast verdict.Verdict) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, applied.Outcome, forecast.Outcome)
	assert.Equal(t, applied.Reason, forecast.Reason)
	assert.Equal(t, applied.Class, forecast.Class)
	assert.Equal(t, applied.Cause, forecast.Cause)
	assert.Equal(t, applied.Table, forecast.Table)
	assert.NotEmpty(t, forecast.Detail)
	assert.Contains(t, applied.Detail, forecast.Detail)
}

// The stopped statement
//
//	ALTER TABLE orders DROP COLUMN note, ALTER COLUMN sku TYPE varchar(10)
//
// died right after its swap committed, leaving its row in cutover. Under
// --restart the run refuses it as restart-swap-committed, since a restart
// cannot discard a run whose shape is already live, and the dry run's
// preflight forecasts the same verdict instead of planning the restart.
func TestAdmitCopySwapPreflightForecastsARestartOverACommittedSwap(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			DROP COLUMN note,
			ALTER COLUMN sku TYPE varchar(10)`))
	require.NoError(t, err)
	first := f.options()
	first.AllowDestructive = f.schema + ".orders"
	f.crashAfterSwap(t, st, first)

	opts := f.options()
	opts.AllowDestructive = f.schema + ".orders"
	opts.CopySwap.Restart = f.schema + ".orders"
	forecast, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, st, readStopped(t, f.pool, f.schema, "orders"), router.Statement{}, opts)
	require.NoError(t, err)
	require.True(t, refused, "the dry run forecasts the run's refusal")
	assert.Equal(t, verdict.Cause(schemachange.CauseRestartSwapCommitted), forecast.Cause)

	applied, err := Run(t.Context(), f.pool, st, opts)
	require.NoError(t, err)
	assertForecastsTheRunsRefusal(t, applied, forecast)
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase, "neither the forecast nor the run discarded the row")
}

// A KeepOld run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// finished and left its retained source under the _old name. The next
// copy-and-swap of the table,
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// is refused by the run as resume-row-terminal while that rollback window
// is open, and the dry run's preflight forecasts the same verdict instead
// of planning the retype.
func TestAdmitCopySwapPreflightForecastsADoneRowWhoseRetainedSourceStands(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	keep := f.options()
	keep.CopySwap.KeepOld = true
	v, err := f.run(t, `ALTER TABLE {schema}.orders DROP COLUMN note`, keep)
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)

	retype, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	forecast, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, retype, readStopped(t, f.pool, f.schema, "orders"), rs, f.options())
	require.NoError(t, err)
	require.True(t, refused, "the dry run forecasts the run's refusal")
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), forecast.Cause)

	applied, err := Run(t.Context(), f.pool, retype, f.options())
	require.NoError(t, err)
	assertForecastsTheRunsRefusal(t, applied, forecast)
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing ran for the refused statement")
}

// The stopped statement
//
//	ALTER TABLE orders DROP COLUMN note, ALTER COLUMN sku TYPE varchar(10)
//
// died right after its swap committed. Running it again without --restart
// finishes it, which is what the restart-swap-committed refusal tells the
// operator to do, so the dry run of that rerun is not refused.
func TestAdmitCopySwapPreflightDoesNotRefuseTheRerunOfACommittedSwap(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			DROP COLUMN note,
			ALTER COLUMN sku TYPE varchar(10)`))
	require.NoError(t, err)
	first := f.options()
	first.AllowDestructive = f.schema + ".orders"
	f.crashAfterSwap(t, st, first)

	opts := f.options()
	opts.AllowDestructive = f.schema + ".orders"
	_, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, st, readStopped(t, f.pool, f.schema, "orders"), router.Statement{}, opts)
	require.NoError(t, err)
	assert.False(t, refused, "the rerun that finishes the committed swap is not refused")
}

// The stopped statement
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped at its cutover save, before its swap ran, so its row is in
// cutover while the catalog still shows the source under its own name:
// the swap reads as not swapped, a run back before its point of no
// return. Under --restart the dry run plans the restart rather than
// forecast restart-swap-committed, and the run with the same options
// discards the stopped run and executes the retype on a shadow of its own.
func TestAdmitCopySwapPreflightDoesNotRefuseARestartOverACutoverRowWhoseSwapNeverRan(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	first := f.options()
	first.CopySwap.OnCheckpoint = (&progressLog{stopAt: checkpoint.PhaseCutover}).hook
	_, err = Run(t.Context(), f.pool, st, first)
	require.ErrorIs(t, err, errHostStopped)
	require.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase)
	require.Equal(t, "integer", f.columnType(t, "orders", "qty"), "the swap never ran")

	opts := f.options()
	opts.CopySwap.Restart = f.schema + ".orders"
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	forecast, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, st, readStopped(t, f.pool, f.schema, "orders"), rs, opts)
	require.NoError(t, err)
	assert.False(t, refused, "a restart over a swap that never ran is planned, not refused: %s: %s", forecast.Cause, forecast.Detail)
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase, "the dry run discarded nothing")

	applied, err := Run(t.Context(), f.pool, st, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, applied.Outcome, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"))
}

// A finished run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// that kept no old table leaves a done row and nothing under the _old
// name, which the next copy-and-swap replaces, so the dry run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// plans the retype.
func TestAdmitCopySwapPreflightDoesNotRefuseADoneRowWithNoRetainedSource(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	v, err := f.run(t, `ALTER TABLE {schema}.orders DROP COLUMN note`, f.options())
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	require.Equal(t, checkpoint.PhaseDone, f.inspectRow(t).Phase)

	retype, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	_, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, retype, readStopped(t, f.pool, f.schema, "orders"), rs, f.options())
	require.NoError(t, err)
	assert.False(t, refused, "no retained source stands, so the dry run plans the retype")
}

// A KeepOld run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// left its retained source under the _old name. A desired file that
// retypes qty, through copy-and-swap, and adds label, natively:
//
//	CREATE TABLE orders (
//		id    bigserial PRIMARY KEY,
//		qty   bigint NOT NULL,
//		sku   text,
//		label text
//	);
//
// is refused whole as resume-row-terminal, by its dry run and by the run,
// before any planned statement runs, so label is not added ahead of a
// retype the run would refuse.
func TestAdmitPlanCopySwapPreflightForecastsADoneRowWhoseRetainedSourceStands(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	keep := f.options()
	keep.CopySwap.KeepOld = true
	v, err := f.run(t, `ALTER TABLE {schema}.orders DROP COLUMN note`, keep)
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)

	desired, err := statement.ParseDesired(`
		CREATE TABLE orders (
			id    bigserial PRIMARY KEY,
			qty   bigint NOT NULL,
			sku   text,
			label text
		);
		CREATE INDEX orders_qty_idx ON orders (qty);`)
	require.NoError(t, err)
	opts := f.options()
	opts.CopySwap.BlockWrites = ""
	report, err := diffplan.Plan(t.Context(), f.pool, diffplan.Request{Schema: f.schema, Desired: desired})
	require.NoError(t, err)

	forecast, admitted, err := AdmitPlanCopySwapPreflight(t.Context(), f.pool, report, readStopped(t, f.pool, report.Schema, report.Table), opts)
	require.NoError(t, err)
	require.False(t, admitted, "the dry run forecasts the run's refusal")
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), forecast.Cause)

	applied, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: desired}, opts)
	require.NoError(t, err)
	assert.Equal(t, applied, forecast, "the dry run forecasts the refusal the run gives")
	var labels int
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'label'`, f.schema).Scan(&labels))
	assert.Zero(t, labels, "the native ADD COLUMN did not run ahead of the refused retype")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"))
}

// A run of
//
//	ALTER TABLE orders
//		DROP COLUMN note,
//		ALTER COLUMN sku TYPE varchar(10)
//
// stopped in cutover with its swap committed, so the rerun only finishes
// the swap and asks for no disk. The dry run reads the stopped run, and
// the row is then deleted, as a run that finishes or is discarded in
// between deletes it. The preflight handed the earlier read still reads
// the swap's outcome for the cutover row that read records and asks the
// rerun for nothing, so one byte of free disk admits it. Handed a read
// taken after the delete, which forecasts a fresh run, it asks the whole
// requirement and refuses copy-and-swap-disk-headroom.
func TestAdmitCopySwapPreflightFinishesACommittedSwapFromTheSameRead(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			DROP COLUMN note,
			ALTER COLUMN sku TYPE varchar(10)`))
	require.NoError(t, err)
	first := f.options()
	first.AllowDestructive = f.schema + ".orders"
	f.crashAfterSwap(t, st, first)

	stopped := readStopped(t, f.pool, f.schema, "orders")
	_, err = f.pool.Exec(t.Context(), `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)

	opts := f.options()
	opts.AllowDestructive = f.schema + ".orders"
	opts.CopySwap.FreeDiskBytes = 1
	_, resumes := ResumesStoppedRun(st, stopped, opts)
	require.True(t, resumes, "the read forecasts the rerun that finishes the swap")
	v, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, st, stopped, router.Statement{}, opts)
	require.NoError(t, err)
	assert.False(t, refused, "the committed swap its read records is finished with no disk: %s: %s", v.Reason, v.Detail)

	fresh := readStopped(t, f.pool, f.schema, "orders")
	_, resumes = ResumesStoppedRun(st, fresh, opts)
	require.False(t, resumes, "a read after the delete forecasts a fresh run")
	routed := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	v, refused, err = AdmitCopySwapPreflight(t.Context(), f.pool, st, fresh, routed, opts)
	require.NoError(t, err)
	require.True(t, refused, "a fresh run is asked the whole requirement")
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), v.Cause)
}

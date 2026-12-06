package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// assertForecastsTheRunsRefusal checks that the dry run's forecast is the
// refusal the run gave, by the fields a host routes on. The run's detail
// also names what it holds on the source after it stops, which the dry
// run, having stopped nothing, does not.
func assertForecastsTheRunsRefusal(t *testing.T, applied, forecast verdict.Verdict) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, applied.Outcome, forecast.Outcome)
	assert.Equal(t, applied.Reason, forecast.Reason)
	assert.Equal(t, applied.Class, forecast.Class)
	assert.Equal(t, applied.Cause, forecast.Cause)
	assert.Equal(t, applied.Table, forecast.Table)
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

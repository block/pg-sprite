package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here create orders from a desired file after the retype of qty
// stopped in verifying and the table was then dropped with
//
//	DROP TABLE orders CASCADE
//
// which takes the source and its write fence but leaves the run's shadow
// and its checkpoint row, both describing the dropped table.

// dropOrdersUnderStoppedRetype stops the retype of qty at verifying and
// drops orders, leaving the stopped run's row and shadow standing.
func (f copySwapFixture) dropOrdersUnderStoppedRetype(t *testing.T) {
	t.Helper()
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	f.exec(t, `DROP TABLE {schema}.orders CASCADE`)
	require.False(t, f.relationExists(t, "orders"))
	require.True(t, f.relationExists(t, schemachange.ShadowName(f.schema, "orders")),
		"DROP TABLE takes the source, not the shadow")
}

// ordersDesired is the desired file that creates orders again.
func ordersDesired(t *testing.T) statement.DesiredSchema {
	t.Helper()
	desired, err := statement.ParseDesired(`
		CREATE TABLE orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text,
			sku  text
		);
		CREATE INDEX orders_qty_idx ON orders (qty);`)
	require.NoError(t, err)
	return desired
}

// A desired file that creates orders over the stopped run's row is refused
// whole with copy-and-swap-run-stopped, as the row security doors refuse
// their own create: the row and the shadow describe the dropped table, and
// a table created beside them would meet that row on its next
// copy-and-swap run. Nothing is created, and the row and the shadow stay as
// they were for the operator to remove.
func TestRunDesiredRefusesToCreateATableOverAStoppedCopySwapRun(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.dropOrdersUnderStoppedRetype(t)
	before := f.inspectRow(t)

	res, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: ordersDesired(t)}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, res.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, res.Class)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, res.Cause)
	assert.Empty(t, res.Verdicts, "no statement of the plan ran")
	assert.False(t, f.relationExists(t, "orders"), "nothing was created")
	assert.Equal(t, before, f.inspectRow(t), "the stopped run's row is untouched")
	assert.True(t, f.relationExists(t, schemachange.ShadowName(f.schema, "orders")), "the stopped run's shadow stands")
}

// The dry run of the same file forecasts the refusal the apply gives, the
// whole result alike: the plan creates orders, and AdmitPlanStoppedRun
// reads the stopped run's row for a creating plan as the create path does.
func TestAdmitPlanStoppedRunForecastsTheCreateRefusal(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.dropOrdersUnderStoppedRetype(t)
	desired := ordersDesired(t)

	report, err := diffplan.Plan(t.Context(), f.pool, diffplan.Request{Schema: f.schema, Desired: desired})
	require.NoError(t, err)
	require.NotNil(t, report.TableExists)
	require.False(t, *report.TableExists, "the plan creates orders")
	forecast, refused, err := AdmitPlanStoppedRun(t.Context(), f.pool, report)
	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, forecast.Cause)

	applied, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: desired}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, applied, forecast)
}

// pg-sprite discard proves the shape of the table it discards for, and
// orders is gone, so the stopped run is removed by hand as the refusal
// says: its row deleted and its shadow dropped (the run blocked writes, so
// it holds no slot for pg-sprite reap, and DROP TABLE took its fence). The
// same file then creates orders.
func TestRunDesiredCreatesTheTableOnceTheStoppedRunIsRemovedByHand(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.dropOrdersUnderStoppedRetype(t)
	f.exec(t, `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = '{schema}'
			AND table_name = 'orders'`)
	f.exec(t, `DROP TABLE {schema}.`+schemachange.ShadowName(f.schema, "orders"))

	res, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: ordersDesired(t)}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Len(t, res.Verdicts, 2, "the CREATE TABLE and the index build")
	assert.True(t, f.relationExists(t, "orders"))
	assert.True(t, f.relationExists(t, "orders_qty_idx"))
}

package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/preflight"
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
// they were for pg-sprite discard, which the detail names, to remove.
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
	assert.Contains(t, res.Detail, "run pg-sprite discard "+f.schema+".orders", "the way out is the discard by name")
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
	forecast, refused, err := AdmitPlanStoppedRun(report, readStopped(t, f.pool, report.Schema, report.Table))
	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, forecast.Cause)

	applied, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: desired}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, applied, forecast)
}

// A CREATE TABLE ... PARTITION OF that would make orders over the stopped
// run's row is refused with copy-and-swap-run-stopped before anything is
// created, as a plain create of orders is. The verdict is reported on the
// partitioned parent, as every verdict of the online create of a partition
// is, and the dry run's admission gives the same verdict as the run.
func TestRunRefusesToCreateAPartitionOverAStoppedCopySwapRun(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.dropOrdersUnderStoppedRetype(t)
	f.exec(t, `
		CREATE TABLE {schema}.events (
		    id bigint NOT NULL,
		    at date   NOT NULL
		) PARTITION BY RANGE (at)`)
	before := f.inspectRow(t)
	st, err := statement.ParseOne(f.inSchema(`
		CREATE TABLE {schema}.orders
		    PARTITION OF {schema}.events
		    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`))
	require.NoError(t, err)
	opts := DefaultOptions()
	opts.Connection = f.cfg

	_, forecast, refused, err := AdmitCreatePartition(t.Context(), f.pool, st, opts)
	require.NoError(t, err)
	require.True(t, refused, "the dry run refuses over the stopped run")

	applied, err := Run(t.Context(), f.pool, st, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, applied.Cause)
	assert.Equal(t, f.schema+".events", applied.Table, "the verdict names the partitioned parent")
	assert.Equal(t, st.SQL(), applied.Statement)
	assert.Equal(t, applied, forecast)
	assert.False(t, f.relationExists(t, "orders"), "nothing was created")
	assert.Equal(t, before, f.inspectRow(t), "the stopped run's row is untouched")
}

// discardGoneOrders discards the stopped run on orders, a table no longer
// there, as pg-sprite discard does: by the table's name, with replication
// access proven when the run holds a slot.
func (f copySwapFixture) discardGoneOrders(t *testing.T, logicalDecoding bool) schemachange.Discarded {
	t.Helper()
	gone, err := preflight.CheckTableGone(t.Context(), f.pool, f.schema, "orders", logicalDecoding)
	require.NoError(t, err)
	store, err := checkpoint.NewStore(f.pool, checkpoint.Options{})
	require.NoError(t, err)
	runner, err := schemachange.NewRunner(f.cfg, store, schemachange.RunOptions{})
	require.NoError(t, err)
	discarded, err := runner.DiscardGone(t.Context(), f.pool, gone)
	require.NoError(t, err)
	return discarded
}

// The refusal's remedy is the discard by the table's name, which drops the
// shadow and deletes the row (the run blocked writes, so it holds no slot,
// and DROP TABLE took its fence). The same file then creates orders.
func TestRunDesiredCreatesTheTableOnceTheStoppedRunIsDiscarded(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.dropOrdersUnderStoppedRetype(t)

	discarded := f.discardGoneOrders(t, false)
	assert.Equal(t, schemachange.ShadowName(f.schema, "orders"), discarded.Shadow)
	assert.Equal(t, checkpoint.PhaseVerifying, discarded.RowPhase)

	res, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: ordersDesired(t)}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Len(t, res.Verdicts, 2, "the CREATE TABLE and the index build")
	assert.True(t, f.relationExists(t, "orders"))
	assert.True(t, f.relationExists(t, "orders_qty_idx"))
}

// A live run of the retype, stopped mid-copy, holds a replication slot and
// a publication besides its shadow and row, and DROP TABLE leaves all four.
// The create is refused over them, and its detail names the discard by the
// table's name, which drops all four, slot and publication included. The
// same file then creates orders, and no slot of the run's name is left to
// hold WAL.
func TestRunDesiredCreatesTheTableOnceALiveStoppedRunIsDiscarded(t *testing.T) {
	f := newDecodingCopySwapFixture(t)
	f.createOrders(t)
	live := f.options()
	live.CopySwap.BlockWrites = ""
	f.stopMidCopy(t, `
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`, live)
	slot := f.inspectRow(t).SlotName
	require.NotEmpty(t, slot, "a live run streams through a slot")
	f.exec(t, `DROP TABLE {schema}.orders CASCADE`)

	refused, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: ordersDesired(t)}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, refused.Cause, "%s: %s", refused.Reason, refused.Detail)
	assert.Contains(t, refused.Detail, "run pg-sprite discard "+f.schema+".orders")

	discarded := f.discardGoneOrders(t, true)
	assert.Equal(t, slot, discarded.Slot)
	assert.Equal(t, slot, discarded.Publication)

	res, err := RunDesired(t.Context(), f.pool, DesiredRequest{Schema: f.schema, Desired: ordersDesired(t)}, DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.True(t, f.relationExists(t, "orders"))
	var slotLeft bool
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_replication_slots WHERE slot_name = $1)`, slot).Scan(&slotLeft))
	assert.False(t, slotLeft, "the run's slot no longer holds WAL")
}

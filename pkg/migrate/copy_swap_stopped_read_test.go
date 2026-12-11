package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
)

// A stopped run read for one table forecasts nothing for a plan on
// another: AdmitPlanStoppedRun fails closed rather than judge the plan's
// table by the other table's row, whether the table or the schema differs.
func TestAdmitPlanStoppedRunRefusesARunReadForAnotherTable(t *testing.T) {
	stopped := StoppedRun{schema: "app", table: "orders"}
	for name, report := range map[string]plan.Report{
		"another table":  {Schema: "app", Table: "invoices"},
		"another schema": {Schema: "archive", Table: "orders"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := AdmitPlanStoppedRun(report, stopped)
			assert.ErrorIs(t, err, executor.ErrInvariantViolation)
		})
	}
}

// A host that calls schemachange.CheckCopySwap itself takes the read's row
// from CheckpointReader, so its resume measure counts the row the other
// forecasts answered from: the stopped run's row when there is one, and
// checkpoint.ErrNotFound when the read found none, which the measure reads
// as no resume. A read for another table, or the zero read, is refused
// before it can stand in for this table's row.
func TestStoppedRunCheckpointReaderHandsBackTheRowItRead(t *testing.T) {
	row := checkpoint.Checkpoint{Schema: "app", Table: "orders", Phase: checkpoint.PhaseCopying}
	stopped := StoppedRun{schema: "app", table: "orders", run: stoppedRun{cp: row, found: true}}
	reader, err := stopped.CheckpointReader("app", "orders")
	require.NoError(t, err)
	got, err := reader.Inspect(t.Context(), "app", "orders")
	require.NoError(t, err)
	assert.Equal(t, row, got, "the row the read recorded")

	none := StoppedRun{schema: "app", table: "orders"}
	reader, err = none.CheckpointReader("app", "orders")
	require.NoError(t, err)
	_, err = reader.Inspect(t.Context(), "app", "orders")
	assert.ErrorIs(t, err, checkpoint.ErrNotFound, "no stopped run")

	for name, read := range map[string]StoppedRun{
		"the zero read":  {},
		"another table":  {schema: "app", table: "invoices"},
		"another schema": {schema: "archive", table: "orders"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := read.CheckpointReader("app", "orders")
			assert.ErrorIs(t, err, executor.ErrInvariantViolation)
		})
	}
}

// The imperative forecasts fail closed on the same mistake: a read taken for
// another table, in another schema, or the zero StoppedRun, handed for a
// statement that names a table, is an invariant violation, not "nothing
// stopped". An unqualified statement takes the read of its table in the
// schema the table resolved to.
func TestImperativeStoppedRunForecastsRefuseAReadForAnotherTable(t *testing.T) {
	drop, err := statement.ParseOne(`
		ALTER TABLE app.orders
			DROP COLUMN note`)
	require.NoError(t, err)
	for name, read := range map[string]StoppedRun{
		"the zero read":  {},
		"another table":  {schema: "app", table: "invoices"},
		"another schema": {schema: "archive", table: "orders"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := AdmitStoppedRun(drop, read, Options{})
			assert.ErrorIs(t, err, executor.ErrInvariantViolation, "AdmitStoppedRun")
			_, _, err = AdmitCopySwapRoute(drop, read, router.Statement{}, Options{})
			assert.ErrorIs(t, err, executor.ErrInvariantViolation, "AdmitCopySwapRoute")
			opts := Options{}
			opts.CopySwap.Restart = "app.orders"
			err = CheckCopySwapAcknowledgements(drop, read, router.Statement{}, opts)
			assert.ErrorIs(t, err, executor.ErrInvariantViolation, "CheckCopySwapAcknowledgements under --restart")
		})
	}

	unqualified, err := statement.ParseOne(`
		ALTER TABLE orders
			DROP COLUMN note`)
	require.NoError(t, err)
	_, refused, err := AdmitStoppedRun(unqualified, StoppedRun{schema: "app", table: "orders"}, Options{})
	require.NoError(t, err)
	assert.False(t, refused, "no run is stopped on the table the read found")
}

// Every phase a stopped run can be in has a ResumePhase constant spelled
// as the checkpoint spells the phase, which is the value the dry run
// marks the resume with.
func TestResumePhaseConstantsCoverTheNonTerminalCheckpointPhases(t *testing.T) {
	known := []plan.ResumePhase{
		plan.ResumeCopying, plan.ResumeCatchingUp, plan.ResumeReconciling,
		plan.ResumeVerifying, plan.ResumeCutover,
	}
	var phases int
	for p := checkpoint.PhaseCopying; p <= checkpoint.PhaseFailed; p++ {
		if p.Terminal() {
			continue
		}
		phases++
		assert.Contains(t, known, plan.ResumePhase(p.String()), p.String())
	}
	assert.Equal(t, len(known), phases, "one constant per non-terminal phase")
}

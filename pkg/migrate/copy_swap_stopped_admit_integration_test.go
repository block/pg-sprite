package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here call the dry run's checks for a copy-and-swap run stopped
// on orders — the retype of qty stopped in verifying — and read the verdict
// each forecasts, which must be the one the apply would give.

// The dry run of an unqualified
//
//	ALTER TABLE orders DROP COLUMN note
//
// resolves orders to the fixture's schema, as Run does before it builds its
// verdict, so the forecast names the statement qualified, as Run's refusal
// does, and a host comparing the two sees one statement.
func TestAdmitStoppedRunNamesAnUnqualifiedStatementQualified(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)

	drop, err := statement.ParseOne(`
		ALTER TABLE orders
			DROP COLUMN note`)
	require.NoError(t, err)
	v, refused, err := AdmitStoppedRun(drop, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.NoError(t, err)
	require.True(t, refused)
	f.requireStoppedRunRefusal(t, v)
	named, err := statement.ParseOne(v.Statement)
	require.NoError(t, err, v.Statement)
	assert.Equal(t, f.schema, named.Schema(), v.Statement)
	assert.Equal(t, "orders", named.Table(), v.Statement)
}

// Under the restart acknowledgement Run discards the stopped run on orders
// instead of refusing another statement over it, so the dry run's forecast
// of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE numeric
//
// with the same acknowledgement is not refused either, while without it the
// same statement meets the stopped run.
func TestAdmitStoppedRunIsLiftedByTheRestartAcknowledgement(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	retype, err := statement.ParseOne(`
		ALTER TABLE orders
			ALTER COLUMN qty TYPE numeric`)
	require.NoError(t, err)

	_, refused, err := AdmitStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.NoError(t, err)
	require.True(t, refused, "without the acknowledgement another statement meets the stopped run")

	restart := Options{}
	restart.CopySwap.Restart = f.schema + ".orders"
	_, refused, err = AdmitStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), restart)
	require.NoError(t, err)
	assert.False(t, refused, "the run discards the stopped run under --restart, so the dry run does not refuse")
}

// A host asks what the stopped retype of qty does to a statement with
// AdmitStoppedRun and ResumesStoppedRun together. Another change,
//
//	ALTER TABLE orders DROP COLUMN note
//
// is refused and resumes nothing. The stopped statement itself, spelled
// unqualified,
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// is not refused and resumes the run stopped in verifying, except under
// the restart acknowledgement, where Run discards the run and starts over.
func TestResumesStoppedRunAnswersOnlyForTheStoppedStatement(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)

	drop, err := statement.ParseOne(`
		ALTER TABLE orders
			DROP COLUMN note`)
	require.NoError(t, err)
	_, refused, err := AdmitStoppedRun(drop, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.NoError(t, err)
	assert.True(t, refused, "another statement meets the stopped run")
	_, resumes := ResumesStoppedRun(drop, readStopped(t, f.pool, f.schema, "orders"), Options{})
	assert.False(t, resumes, "another statement resumes nothing")

	retype, err := statement.ParseOne(`
		ALTER TABLE orders
			ALTER COLUMN qty TYPE bigint`)
	require.NoError(t, err)
	_, refused, err = AdmitStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.NoError(t, err)
	assert.False(t, refused, "the stopped statement is not refused over its own run")
	resume, resumes := ResumesStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.True(t, resumes, "the stopped statement resumes its run")
	assert.Equal(t, plan.ResumeVerifying, resume.Phase)
	assert.Equal(t, plan.ResumeOffline, resume.Mode, "the stopped run fenced the source's writes")
	row := f.inspectRow(t)
	assert.True(t, row.UpdatedAt.Equal(resume.LastSaved), "the resume names the row's last save: %v, row %v", resume.LastSaved, row.UpdatedAt)

	restart := Options{}
	restart.CopySwap.Restart = f.schema + ".orders"
	_, resumes = ResumesStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), restart)
	assert.False(t, resumes, "under --restart the run starts over rather than resume")
}

// The retype
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped by a run that blocked the table's writes refuses every desired
// plan, as RunDesired refuses it. A plan whose first statement is the
// stopped retype would resume the run in live mode, since desired-state
// execution takes no block-writes acknowledgement, and is refused with
// resume-mode-mismatch; a plan whose first statement is any other change,
//
//	ALTER TABLE orders ADD COLUMN extra text
//
// meets the stopped run and is refused with copy-and-swap-run-stopped.
func TestAdmitPlanStoppedRunRefusesEveryDesiredPlanOverARunThatBlockedWrites(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)

	resume := plan.Report{Schema: f.schema, Table: "orders", Statements: []plan.Statement{{SQL: f.inSchema(`
		ALTER TABLE {schema}.orders
			ALTER COLUMN qty TYPE bigint`)}}}
	res, refused, err := AdmitPlanStoppedRun(resume, readStopped(t, f.pool, resume.Schema, resume.Table))
	require.NoError(t, err)
	require.True(t, refused, "the plan's first statement is the stopped run's own, which only a block-writes run resumes")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), res.Cause)

	other := plan.Report{Schema: f.schema, Table: "orders", Statements: []plan.Statement{{SQL: f.inSchema(`
		ALTER TABLE {schema}.orders
			ADD COLUMN extra text`)}}}
	res, refused, err = AdmitPlanStoppedRun(other, readStopped(t, f.pool, other.Schema, other.Table))
	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, res.Cause)
}

// A stopped run's row in another format — the state a rolling upgrade
// leaves, which this engine cannot judge — still holds the table while the
// run's shadow stands, so every dry-run check refuses over it, fail closed,
// as Run does: the alter, the empty and the non-empty desired plan, and the
// row security change.
func TestStoppedRunChecksRefuseOverARowOfAnotherFormat(t *testing.T) {
	f := newCopySwapFixtureOwnStore(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	f.exec(t, `UPDATE pgsprite.pgsprite_checkpoint SET format_version = format_version + 1`)

	drop, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			DROP COLUMN note`))
	require.NoError(t, err)
	v, refused, err := AdmitStoppedRun(drop, readStopped(t, f.pool, f.schema, "orders"), Options{})
	require.NoError(t, err)
	require.True(t, refused, "alter")
	f.requireStoppedRunRefusal(t, v)

	for name, statements := range map[string][]plan.Statement{
		"empty plan": nil,
		"non-empty plan": {{SQL: f.inSchema(`
			ALTER TABLE {schema}.orders
				ALTER COLUMN qty TYPE bigint`)}},
	} {
		res, refused, err := AdmitPlanStoppedRun(plan.Report{Schema: f.schema, Table: "orders", Statements: statements}, readStopped(t, f.pool, f.schema, "orders"))
		require.NoError(t, err, name)
		require.True(t, refused, name)
		assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, res.Cause, name)
	}

	v, refused, err = AdmitRowSecurityStoppedRun(t.Context(), f.pool, f.schema, "orders")
	require.NoError(t, err)
	require.True(t, refused, "row security")
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, v.Cause)
	assert.Equal(t, f.schema+".orders", v.Table)
}

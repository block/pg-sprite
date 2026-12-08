package migrate

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// readStopped reads the stopped run on schema.table for a forecast.
func readStopped(t *testing.T, pool *pgxpool.Pool, schema, table string) StoppedRun {
	t.Helper()
	stopped, err := ReadStoppedRun(t.Context(), pool, schema, table)
	require.NoError(t, err)
	return stopped
}

// A dry run reads the stopped run once and every forecast answers from
// that read. The retype of qty stops in verifying, the dry run reads its
// row, and the row is then deleted, as a run that finishes or is discarded
// between two forecasts deletes it:
//
//	DELETE FROM pgsprite.pgsprite_checkpoint
//	WHERE schema_name = '<schema>' AND table_name = 'orders'
//
// The forecasts made from the earlier read still agree with each other:
// the retype resumes the run stopped in verifying, the closed route
// refuses that resume, and another statement is refused over the run. A
// read taken after the delete finds no stopped run, so a forecast that
// read the row again would have mixed the two.
func TestStoppedRunForecastsAnswerFromOneRead(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	drop, err := statement.ParseOne(`
		ALTER TABLE orders
			DROP COLUMN note`)
	require.NoError(t, err)

	stopped := readStopped(t, f.pool, f.schema, "orders")
	_, err = f.pool.Exec(t.Context(), `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)

	resume, resumes := ResumesStoppedRun(retype, stopped, Options{})
	require.True(t, resumes, "the retype resumes the run the read found")
	assert.Equal(t, plan.ResumeVerifying, resume.Phase)
	v, refused, err := AdmitCopySwapRoute(retype, stopped, router.Statement{}, Options{})
	require.NoError(t, err)
	require.True(t, refused, "a resume through the closed route is refused")
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, v.Cause)
	v, refused, err = AdmitStoppedRun(drop, stopped, Options{})
	require.NoError(t, err)
	require.True(t, refused, "another statement is refused over the run the read found")
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, v.Cause)
	restart := Options{}
	restart.CopySwap.Restart = f.schema + ".orders"
	assert.NoError(t, CheckCopySwapAcknowledgements(retype, stopped, router.Statement{}, restart),
		"--restart of the stopped statement starts its run over, whatever it routes to now")
	res, refused, err := AdmitPlanStoppedRun(plan.Report{Schema: f.schema, Table: "orders"}, stopped)
	require.NoError(t, err)
	require.True(t, refused, "an empty plan is refused over the run the read found")
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, res.Cause)

	_, resumes = ResumesStoppedRun(retype, readStopped(t, f.pool, f.schema, "orders"), Options{})
	assert.False(t, resumes, "a read after the delete finds no stopped run")
}

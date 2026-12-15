package migrate

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// preflightDiskMargin is the slack a free-disk figure carries above the
// remaining need, for a page orders gains between the test's size reading
// and the preflight's. It is far below the shadow's size, so the figure
// admits a resume only with the shadow's discount.
const preflightDiskMargin int64 = 64 << 10

// totalRelationSize is the server's total size of table in the fixture's
// schema: heap, indexes, and TOAST.
func (f copySwapFixture) totalRelationSize(t *testing.T, table string) int64 {
	t.Helper()
	var size int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT pg_total_relation_size($1::regclass)`,
		pgx.Identifier{f.schema, table}.Sanitize()).Scan(&size))
	return size
}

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

// The dry run's copy-and-swap preflight counts what the stopped run holds
// from the same read its resume forecast answers from. The retype of qty
// stops in verifying, holding a shadow with every row, and the operator
// measures free disk for the resume alone: the rest of the shadow's
// headroom and no more. The dry run reads the stopped run, and the row is
// then deleted, as a run that finishes or is discarded in between deletes
// it:
//
//	DELETE FROM pgsprite.pgsprite_checkpoint
//	WHERE schema_name = '<schema>' AND table_name = 'orders'
//
// The preflight handed the earlier read still discounts the shadow and
// admits the statement the read forecasts as a resume. Handed a read
// taken after the delete, which forecasts a fresh run, it asks the whole
// requirement and refuses copy-and-swap-disk-headroom at the same figure.
func TestAdmitCopySwapPreflightMeasuresTheResumeFromTheSameRead(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	// Vacuumed up front, so autovacuum adds no visibility or free-space
	// map to orders between the test's size reading and the preflight's.
	f.exec(t, `VACUUM {schema}.orders`)
	retype := f.stopRetypeAtVerifying(t)

	tableBytes := f.totalRelationSize(t, "orders")
	shadowBytes := f.totalRelationSize(t, schemachange.ShadowName(f.schema, "orders"))
	require.Greater(t, shadowBytes, preflightDiskMargin, "the shadow alone is more than the margin, so the resume needs its discount")
	opts := f.options()
	opts.CopySwap.FreeDiskBytes = 2*tableBytes - shadowBytes + preflightDiskMargin

	stopped := readStopped(t, f.pool, f.schema, "orders")
	_, err := f.pool.Exec(t.Context(), `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)

	_, resumes := ResumesStoppedRun(retype, stopped, opts)
	require.True(t, resumes, "the read forecasts a resume")
	v, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, retype, stopped, router.Statement{}, opts)
	require.NoError(t, err)
	assert.False(t, refused, "the resume is discounted the shadow its read records: %s: %s", v.Reason, v.Detail)

	fresh := readStopped(t, f.pool, f.schema, "orders")
	_, resumes = ResumesStoppedRun(retype, fresh, opts)
	require.False(t, resumes, "a read after the delete forecasts a fresh run")
	routed := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	v, refused, err = AdmitCopySwapPreflight(t.Context(), f.pool, retype, fresh, routed, opts)
	require.NoError(t, err)
	require.True(t, refused, "a fresh run is asked the whole requirement")
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), v.Cause)
}

// The preflight decides whether the statement resumes from the read it is
// handed too, not from a row it reads again. With the copy-and-swap route
// closed, a statement the read forecasts as a resume is still handed back
// to copy-and-swap, so it is refused over the closed route; the row is
// deleted after the read, so a decision taken from a second read would see
// no stopped run and pass the statement on unrouted. Handed a read taken
// after the delete, the same statement, routed nowhere, is not refused.
func TestAdmitCopySwapPreflightDecidesResumeFromTheSameRead(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	stopped := readStopped(t, f.pool, f.schema, "orders")
	_, err := f.pool.Exec(t.Context(), `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)
	opts := f.options()
	opts.CopySwap.Enabled = false

	_, resumes := ResumesStoppedRun(retype, stopped, opts)
	require.True(t, resumes, "the read forecasts a resume")
	v, refused, err := AdmitCopySwapPreflight(t.Context(), f.pool, retype, stopped, router.Statement{}, opts)
	require.NoError(t, err)
	require.True(t, refused, "a resume over a closed route is refused: %s: %s", v.Reason, v.Detail)

	fresh := readStopped(t, f.pool, f.schema, "orders")
	v, refused, err = AdmitCopySwapPreflight(t.Context(), f.pool, retype, fresh, router.Statement{}, opts)
	require.NoError(t, err)
	assert.False(t, refused, "a read after the delete forecasts no resume, and the statement is routed nowhere: %s: %s", v.Reason, v.Detail)
}

package migrate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here change a table by hand while a copy-and-swap run on it is
// stopped, and then run the stopped statement again. Which table changed
// decides the refusal: the source changing under the run is the
// environment's doing, while a shadow that no longer matches its own row is
// not something the environment explains.

// A run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped in verifying leaves its shadow, its fence on the source, and its
// row. Someone then adds a column to the source by hand:
//
//	ALTER TABLE orders ADD COLUMN gift_note text
//
// The shadow was built from the source before that column existed, so the
// stopped run cannot resume, and running the retype again is refused as
// resume-source-changed, an environmental refusal, rather than as a row
// that does not describe its own shadow. The detail names what the run
// leaves and the two ways past it, and nothing is written: the row stays
// in verifying and qty keeps its type. Starting over with the restart
// acknowledgement discards the stopped run and builds a fresh shadow from
// the source as it is now, so the change completes and keeps the column
// added by hand.
func TestRunRefusesToResumeAStoppedRunWhoseSourceChangedByHand(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	shadow := schemachange.ShadowName(f.schema, "orders")
	f.exec(t, `
		ALTER TABLE {schema}.orders
			ADD COLUMN gift_note text`)

	v, err := Run(t.Context(), f.pool, retype, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeSourceChanged), v.Cause)
	assert.True(t, v.WritesBlocked, "the stopped run's fence still stands")
	assert.Contains(t, v.Detail, "shadow table "+f.schema+"."+shadow)
	assert.Contains(t, v.Detail, "the write fence on "+f.schema+".orders")
	assert.Contains(t, v.Detail, "the checkpoint row in phase verifying")
	assert.Contains(t, v.Detail, "--restart "+f.schema+".orders")
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.NotContains(t, v.Detail, "RunOptions", "the detail names the CLI's commands, not the library's options")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the refusal wrote nothing")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was executed")

	restart := f.options()
	restart.CopySwap.Restart = f.schema + ".orders"
	v, err = Run(t.Context(), f.pool, retype, restart)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, "bigint", f.columnType(t, "orders", "qty"), "the restarted change is live")
	assert.True(t, f.hasColumn(t, "orders", "gift_note"), "the column added by hand is kept")
	assert.EqualValues(t, 2500, f.rowCount(t, "orders"))
	assert.Equal(t, checkpoint.PhaseDone, f.inspectRow(t).Phase)
}

// The same stopped run, with the source's metadata changed by hand rather
// than its columns or indexes:
//
//	COMMENT ON TABLE orders IS 'changed by hand'
//
// The comment is part of what the swap carries to the live table, so the
// shadow no longer embodies the statement against this source either, and
// the rerun is refused as resume-source-changed with nothing written.
func TestRunRefusesToResumeAStoppedRunWhoseSourceMetadataChangedByHand(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	f.exec(t, `COMMENT ON TABLE {schema}.orders IS 'changed by hand'`)

	v, err := Run(t.Context(), f.pool, retype, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeSourceChanged), v.Cause)
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the refusal wrote nothing")
}

// A run of the same retype over an orders table with no column-owned
// sequence, so nothing of the shadow depends on the source:
//
//	CREATE TABLE orders (id bigint PRIMARY KEY, qty integer NOT NULL)
//
// stopped in verifying. Someone then drops the source and creates it again
// under its name with the same columns, as a restore from a dump or a
// scripted drop and recreate does:
//
//	DROP TABLE orders;
//	CREATE TABLE orders (id bigint PRIMARY KEY, qty integer NOT NULL);
//
// The new table has the old one's shape, so both fingerprints still match,
// but it is another relation: the shadow was filled from rows that are
// gone. The rerun is refused as resume-source-changed, naming what the run
// leaves, rather than as a row that does not describe its own shadow, and
// nothing is written.
func TestRunRefusesToResumeAStoppedRunWhoseSourceWasRecreated(t *testing.T) {
	f := newCopySwapFixture(t)
	f.exec(t, `
		CREATE TABLE {schema}.orders (
			id  bigint PRIMARY KEY,
			qty integer NOT NULL
		)`)
	f.exec(t, `
		INSERT INTO {schema}.orders (id, qty)
		SELECT g, g FROM generate_series(1, 500) g`)
	retype := f.stopRetypeAtVerifying(t)
	f.exec(t, `DROP TABLE {schema}.orders`)
	f.exec(t, `
		CREATE TABLE {schema}.orders (
			id  bigint PRIMARY KEY,
			qty integer NOT NULL
		)`)

	v, err := Run(t.Context(), f.pool, retype, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeSourceChanged), v.Cause)
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the refusal wrote nothing")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was executed")
}

// The same stopped run, but the column is added to its shadow by hand
// instead:
//
//	ALTER TABLE <shadow> ADD COLUMN stray text
//
// The source is as the run left it, so nothing outside the engine's own
// relations explains the difference: the row no longer describes the
// shadow under its name, and running the retype again is refused as
// resume-row-mismatch, an invariant violation, with nothing written. The
// shadow under its name is still the run's, so the detail names it, the
// fence, and the row as what the run leaves, and the two commands past it.
func TestRunRefusesToResumeAStoppedRunWhoseShadowChangedByHand(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	shadow := schemachange.ShadowName(f.schema, "orders")
	f.exec(t, `
		ALTER TABLE {schema}.`+shadow+`
			ADD COLUMN stray text`)

	v, err := Run(t.Context(), f.pool, retype, f.options())
	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.ClassInvariantViolation, v.Class)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeRowMismatch), v.Cause)
	assert.True(t, v.WritesBlocked, "the stopped run's fence still stands")
	assert.Contains(t, v.Detail, "shadow table "+f.schema+"."+shadow)
	assert.Contains(t, v.Detail, "the write fence on "+f.schema+".orders")
	assert.Contains(t, v.Detail, "--restart "+f.schema+".orders")
	assert.Contains(t, v.Detail, "pg-sprite discard "+f.schema+".orders")
	assert.NotContains(t, v.Detail, "RunOptions", "the detail names the CLI's commands, not the library's options")
	assert.True(t, strings.HasSuffix(v.Detail, "the source stays fenced against writes until the run is started over or discarded"),
		"a changed shadow offers no resume: %s", v.Detail)
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the refusal wrote nothing")
	assert.Equal(t, "integer", f.columnType(t, "orders", "qty"), "nothing was executed")
}

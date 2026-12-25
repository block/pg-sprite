package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// stopLiveRun stops a live run while it catches up, leaving its shadow,
// its slot and publication, and its row, and returns the row.
func stopLiveRun(t *testing.T, f reconcileFixture) checkpoint.Checkpoint {
	t.Helper()
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseCatchingUp}).hook})
	require.ErrorIs(t, err, errStopHere)
	stopped, err := f.store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	return stopped
}

// stopLiveRunAndRemakeTable stops a live run while it catches up, then
// drops its table and makes one under the name, which leaves the run's
// publication publishing no table:
//
//	DROP TABLE orders CASCADE;
//	CREATE TABLE orders (id bigint PRIMARY KEY);
//
// It returns the stopped run's row and the new table's proven shape.
func stopLiveRunAndRemakeTable(t *testing.T, f reconcileFixture) (checkpoint.Checkpoint, preflight.CopySwapShape) {
	t.Helper()
	stopped := stopLiveRun(t, f)
	f.exec(t, `DROP TABLE %s CASCADE`)
	f.exec(t, `
		CREATE TABLE %s (
			id bigint PRIMARY KEY
		)`)
	return stopped, proveShape(t, f.pool, f.table.Schema, f.table.Table, true)
}

// stopLiveRunAndEmptyPublication stops a live run while it catches up, then
// takes its table out of the run's publication by hand, which leaves the
// publication publishing no table while the run's source still stands:
//
//	ALTER PUBLICATION pgsprite_... DROP TABLE orders;
//
// It returns the stopped run's row and the table's proven shape.
func stopLiveRunAndEmptyPublication(t *testing.T, f reconcileFixture) (checkpoint.Checkpoint, preflight.CopySwapShape) {
	t.Helper()
	stopped := stopLiveRun(t, f)
	f.exec(t, `ALTER PUBLICATION `+pgx.Identifier{stopped.PublicationName}.Sanitize()+` DROP TABLE %s`)
	return stopped, proveShape(t, f.pool, f.table.Schema, f.table.Table, true)
}

// A live run stopped while it catches up leaves its shadow, its slot and
// publication, and its row. Its table is then dropped, which takes the
// table out of the publication, and a table is made under the name
// (stopLiveRunAndRemakeTable). The run's row records its source by OID, and
// no relation bears that OID any more, so the source was dropped and the
// empty publication is the run's own: the discard takes it with the slot,
// in one call, with no publication to drop by hand, and reports the source
// replaced.
func TestRunnerDiscardTakesThePublicationALiveRunsDroppedSourceEmptied(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped, shape := stopLiveRunAndRemakeTable(t, f)
	require.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, shape))

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:         f.table.Schema,
		Table:          f.table.Table,
		RowPhase:       checkpoint.PhaseCatchingUp,
		Shadow:         stopped.ShadowTable,
		Slot:           stopped.SlotName,
		Publication:    stopped.PublicationName,
		SourceReplaced: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape), "nothing of the run remains")
}

// A restart over the same row takes the same path as the discard: the
// run's recorded source was dropped, so the restart drops the old run's
// shadow, its slot, the publication the source's drop emptied, and its
// row, then runs the change fresh on the table made under the name. That
// table carries the column the change retypes, so the run completes:
//
//	DROP TABLE workload CASCADE;
//	CREATE TABLE workload (
//		id     bigint PRIMARY KEY,
//		amount numeric(12,2) NOT NULL
//	);
//
// The restart is quiesced, so the slot it drops is only the old run's, and
// nothing of the old run remains; the new run leaves only its done row.
func TestRunnerRestartTakesThePublicationALiveRunsDroppedSourceEmptied(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopLiveRun(t, f)
	f.exec(t, `DROP TABLE %s CASCADE`)
	f.exec(t, `
		CREATE TABLE %s (
			id     bigint PRIMARY KEY,
			amount numeric(12,2) NOT NULL
		)`)
	shape := proveShape(t, f.pool, f.table.Schema, f.table.Table, true)
	require.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, shape))

	result, err := f.runOn(t, f.quiescedTarget(t), schemachange.RunOptions{Restart: true})
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft, "the publication went with the slot")
	assert.NotEqual(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	assert.Equal(t, leftoverState{Row: true}, readLeftovers(t, f.pool, shape),
		"the old run's shadow, slot, and publication are gone; the row is the new run's, done")
}

// The run's recorded source was dropped, but the publication of the
// slot's name was then altered to publish inserts alone:
//
//	ALTER PUBLICATION pgsprite_... SET (publish = 'insert');
//
// A dropped source empties the route's publication but does not change
// its settings, so the publication is not one the drop takes even under
// the proof. The discard refuses it as resume-publication-foreign before
// it drops anything: the shadow, the slot, the publication, and the row
// all stand.
func TestRunnerDiscardRefusesAForeignPublicationOfADroppedSourceBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped, shape := stopLiveRunAndRemakeTable(t, f)
	_, err := f.pool.Exec(t.Context(), `ALTER PUBLICATION `+pgx.Identifier{stopped.PublicationName}.Sanitize()+` SET (publish = 'insert')`)
	require.NoError(t, err)
	want := leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft, "the slot was not dropped first")
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.Equal(t, want, readLeftovers(t, f.pool, shape))
}

// The run's source was renamed, not dropped, and its table taken out of
// the run's publication by hand; a table was then made under the old
// name:
//
//	ALTER TABLE workload RENAME TO workload_renamed;
//	ALTER PUBLICATION pgsprite_... DROP TABLE workload_renamed;
//	CREATE TABLE workload (id bigint PRIMARY KEY);
//
// The table under the name is another, but the relation the row records
// by OID still stands, so nothing proves the empty publication the
// source's drop emptied. The discard refuses it as
// resume-publication-foreign and drops nothing.
func TestRunnerDiscardRefusesAnEmptiedPublicationOfARenamedSource(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped := stopLiveRun(t, f)
	renamed := pgx.Identifier{f.table.Schema, "workload_renamed"}.Sanitize()
	f.exec(t, `ALTER TABLE %s RENAME TO workload_renamed`)
	_, err := f.pool.Exec(t.Context(), `ALTER PUBLICATION `+pgx.Identifier{stopped.PublicationName}.Sanitize()+` DROP TABLE `+renamed)
	require.NoError(t, err)
	f.exec(t, `
		CREATE TABLE %s (
			id bigint PRIMARY KEY
		)`)
	shape := proveShape(t, f.pool, f.table.Schema, f.table.Table, true)
	want := leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}
	require.Equal(t, want, readLeftovers(t, f.pool, shape))

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, stopped.PublicationName, foreign.Name)
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.False(t, discarded.SourceReplaced, "the recorded source stands under another name")
	assert.Equal(t, want, readLeftovers(t, f.pool, shape))
}

// The run's source still stands, so a publication that publishes no table
// was emptied by hand, not by DROP TABLE, and is not one the engine drops.
// The discard refuses it as resume-publication-foreign naming the
// publication, and drops nothing: the shadow, the slot, the publication,
// and the row all stand, so the operator drops the publication and
// discards again.
func TestRunnerDiscardRefusesAPublicationEmptiedByHandBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped, shape := stopLiveRunAndEmptyPublication(t, f)
	want := leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}
	require.Equal(t, want, readLeftovers(t, f.pool, shape))

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.ErrorIs(t, err, decode.ErrForeignDecodingState)
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft, "the slot was not dropped first")
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, decode.ForeignObjectPublication, foreign.Object)
	assert.Equal(t, stopped.PublicationName, foreign.Name)
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.Equal(t, want, readLeftovers(t, f.pool, shape))

	// With the empty publication dropped by hand, the discard finishes.
	_, err = f.pool.Exec(t.Context(), `DROP PUBLICATION `+pgx.Identifier{stopped.PublicationName}.Sanitize())
	require.NoError(t, err)
	discarded, err = discardWith(t, f.cfg, f.store, f.pool, shape)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.table.Schema,
		Table:    f.table.Table,
		RowPhase: checkpoint.PhaseCatchingUp,
		Shadow:   stopped.ShadowTable,
		Slot:     stopped.SlotName,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape), "nothing of the run remains")
}

// A restart over the same row takes the same check as the discard: the
// publication was emptied by hand under a source that stands, so the
// restart refuses it as resume-publication-foreign before dropping
// anything, rather than drop the shadow and the slot and stop at the
// publication.
func TestRunnerRestartRefusesAPublicationEmptiedByHandBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	_, shape := stopLiveRunAndEmptyPublication(t, f)
	want := leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}
	require.Equal(t, want, readLeftovers(t, f.pool, shape))

	_, err := f.runOn(t, f.quiescedTarget(t), schemachange.RunOptions{Restart: true})
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	assert.Equal(t, want, readLeftovers(t, f.pool, shape), "a refused restart drops nothing")
}

// With the row deleted, the discard finds the slot and publication of the
// table's derived name as an orphan. No row records the run's source, so
// nothing proves the empty publication the run's, and the discard refuses
// it before dropping the shadow or the slot.
func TestRunnerDiscardRefusesAnOrphanPublicationThatPublishesNoTableBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped, shape := stopLiveRunAndRemakeTable(t, f)
	f.deleteRow(t)
	want := leftoverState{Shadow: true, Slot: true, Publication: true}
	require.Equal(t, want, readLeftovers(t, f.pool, shape))

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, stopped.SlotName, foreign.Name)
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.Equal(t, want, readLeftovers(t, f.pool, shape))
}

// The check reads the publication of the slot's name, the one the slot's
// drop judges, not the name the row records beside it. A row edited to
// record another publication name is still refused on the slot's
// publication, and nothing is dropped.
func TestRunnerDiscardJudgesThePublicationOfTheSlotsName(t *testing.T) {
	f := newDecodingFixture(t, 100)
	stopped, shape := stopLiveRunAndEmptyPublication(t, f)
	_, err := f.pool.Exec(t.Context(), `
		UPDATE pgsprite.pgsprite_checkpoint
		SET publication_name = 'pgsprite_ffffffff'
		WHERE schema_name = $1
		  AND table_name = $2`, f.table.Schema, f.table.Table)
	require.NoError(t, err)
	want := leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, stopped.SlotName, foreign.Name)
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.Equal(t, want, readLeftovers(t, f.pool, shape))
}

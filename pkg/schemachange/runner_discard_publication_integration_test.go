package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// A live run stopped while it catches up leaves its shadow, its slot and
// publication, and its row. Its table is then dropped, which takes the
// table out of the publication, and a table is made under the name:
//
//	DROP TABLE orders CASCADE;
//	CREATE TABLE orders (id bigint PRIMARY KEY);
//
// The discard proves the new table's shape, but the run's publication now
// publishes no table, which the slot's drop would refuse as not the
// route's once the slot is gone. The discard refuses it first, as
// resume-publication-foreign naming the publication, and drops nothing:
// the shadow, the slot, the publication, and the row all stand, so the
// operator drops the empty publication and discards again.
func TestRunnerDiscardRefusesALiveRunWhosePublicationPublishesNoTableBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseCatchingUp}).hook})
	require.ErrorIs(t, err, errStopHere)
	stopped, err := f.store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	f.exec(t, `DROP TABLE %s CASCADE`)
	f.exec(t, `
		CREATE TABLE %s (
			id bigint PRIMARY KEY
		)`)
	shape := proveShape(t, f.pool, f.table.Schema, f.table.Table, true)
	require.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, shape))

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.ErrorIs(t, err, decode.ErrForeignDecodingState)
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft, "the slot was not dropped first")
	assert.Equal(t, schemachange.CauseResumePublicationForeign, schemachange.RefusalCauseOf(err))
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, decode.ForeignObjectPublication, foreign.Object)
	assert.Equal(t, stopped.PublicationName, foreign.Name)
	assert.True(t, discarded.Nothing(), "nothing is dropped")
	assert.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, shape))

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

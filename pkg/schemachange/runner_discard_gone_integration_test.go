package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here drive Runner.DiscardGone: ending a stopped copy-and-swap
// run whose table was dropped after it stopped, with
//
//	DROP TABLE orders CASCADE
//
// which takes a quiesced run's write fence with it and leaves the shadow,
// a live run's slot and publication, and the checkpoint row. Every outcome
// is checked against the catalog and the checkpoint table, as the
// Runner.Discard tests check theirs.

// proveGone proves schema.table gone for a discard, with replication
// access verified when logicalDecoding is set.
func proveGone(t *testing.T, pool *pgxpool.Pool, schema, table string, logicalDecoding bool) preflight.GoneTable {
	t.Helper()
	gone, err := preflight.CheckTableGone(t.Context(), pool, schema, table, logicalDecoding)
	require.NoError(t, err)
	return gone
}

// discardGoneWith discards gone's table with a fresh Runner over store.
func discardGoneWith(t *testing.T, cfg dbconn.Config, store *checkpoint.Store, pool *pgxpool.Pool, gone preflight.GoneTable) (schemachange.Discarded, error) {
	t.Helper()
	r, err := schemachange.NewRunner(cfg, store, schemachange.RunOptions{})
	require.NoError(t, err)
	return r.DiscardGone(t.Context(), pool, gone)
}

// A quiesced run stopped in verifying, whose table was then dropped,
// leaves its shadow and its row; the fence went with the table. The
// discard drops the shadow and deletes the row, and reports no fence.
func TestRunnerDiscardGoneDropsAQuiescedRunsShadowAndRow(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, gone),
		"DROP TABLE takes the fence and leaves the shadow and the row")

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.schema,
		Table:    "orders",
		RowPhase: checkpoint.PhaseVerifying,
		Shadow:   schemachange.ShadowName(f.schema, "orders"),
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, gone), "nothing of the run remains")

	again, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err, "nothing to discard is an answer, not an error")
	assert.True(t, again.Nothing())
}

// A live run stopped while it catches up, whose table was then dropped,
// leaves its shadow, its slot and publication, and its row. The slot's
// name derives from the table's names, so the discard finds and drops all
// four; the publication, which DROP TABLE left publishing nothing, goes
// with the slot.
func TestRunnerDiscardGoneDropsALiveRunsShadowSlotAndRow(t *testing.T) {
	f := newDecodingFixture(t, 100)
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseCatchingUp}).hook})
	require.ErrorIs(t, err, errStopHere)
	stopped, err := f.store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	f.exec(t, `DROP TABLE %s CASCADE`)
	gone := proveGone(t, f.pool, f.table.Schema, f.table.Table, true)
	require.Equal(t, stopped.SlotName, gone.DecodingName(), "the gone table derives the slot the run named")
	require.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, gone))

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:      f.table.Schema,
		Table:       f.table.Table,
		RowPhase:    checkpoint.PhaseCatchingUp,
		Shadow:      stopped.ShadowTable,
		Slot:        stopped.SlotName,
		Publication: stopped.PublicationName,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, gone), "nothing of the run remains")
}

// An orphan slot, one no checkpoint row names, whose table was then
// dropped leaves a publication of the engine's settings that publishes no
// table. The reaper cannot tell that publication from one an operator
// emptied by hand, so it drops the slot and refuses the publication as
// foreign. The discard of the gone table can tell, on its proof that the
// table is gone, and drops the publication the reaper left.
func TestRunnerDiscardGoneDropsTheEmptiedPublicationTheReaperRefuses(t *testing.T) {
	f := newDecodingFixture(t, 0)
	name := f.target.DecodingName()
	// The publication and slot CreateSlot makes, with no row naming them.
	f.exec(t, `CREATE PUBLICATION `+pgx.Identifier{name}.Sanitize()+` FOR TABLE %s`)
	_, err := f.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err)
	f.exec(t, `DROP TABLE %s CASCADE`)

	reaped, err := f.store.ReapOrphanSlots(t.Context(), f.cfg)
	require.ErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign)
	assert.Equal(t, decode.ForeignObjectPublication, foreign.Object, "the reaper refuses the publication that publishes no table")
	assert.Equal(t, checkpoint.Reaped{Dropped: []string{name}, Failed: name}, reaped)
	gone := proveGone(t, f.pool, f.table.Schema, f.table.Table, true)
	require.Equal(t, leftoverState{Publication: true}, readLeftovers(t, f.pool, gone), "the reaper left the publication")

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:      f.table.Schema,
		Table:       f.table.Table,
		Publication: name,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, gone), "nothing of the run remains")
}

// A live run's slot is dropped over a replication connection, so a proof
// that did not verify replication access is refused before anything is
// dropped: the shadow, the slot, and the row all stand.
func TestRunnerDiscardGoneRefusesASlotWithoutAReplicationProofBeforeDroppingAnything(t *testing.T) {
	f := newDecodingFixture(t, 100)
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseCopying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `DROP TABLE %s CASCADE`)
	gone := proveGone(t, f.pool, f.table.Schema, f.table.Table, false)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Slot: true, Publication: true, Row: true}, readLeftovers(t, f.pool, gone))
}

// A table under the shadow's name that is not the run's shadow — the
// shadow was dropped after the source, and a table of the same owner made
// under its name — is not the run's to drop: the row's proof records the
// shadow the run built by OID, and this is another relation. The discard
// is refused as shadow-foreign-relation and drops nothing.
func TestRunnerDiscardGoneRefusesARelationThatIsNotTheRunsShadow(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shadow := schemachange.ShadowName(f.schema, "orders")
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	f.exec(t, `DROP TABLE %s.`+shadow)
	f.exec(t, `
		CREATE TABLE %s.`+shadow+` (
			id bigint PRIMARY KEY
		)`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseForeignRelation, schemachange.RefusalCauseOf(err))
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, gone),
		"the other table and the row stand")
}

// With no row and no source, a relation under the shadow's name has
// nothing to say whose it is: no owner to check it against, no OID a row
// recorded. The discard refuses it as shadow-unrecorded and drops nothing.
func TestRunnerDiscardGoneRefusesAnUnrecordedShadow(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectRow(t, "orders")
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	require.NoError(t, f.store.Delete(t.Context(), lock, f.schema, "orders", row.Identity()))
	require.NoError(t, lock.Release(t.Context()))
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true}, readLeftovers(t, f.pool, gone))

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseShadowUnrecorded, schemachange.RefusalCauseOf(err))
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true}, readLeftovers(t, f.pool, gone), "the shadow stands")
}

// A name no run left anything under has nothing to discard: the zero
// Discarded with the names set, and no error.
func TestRunnerDiscardGoneWithNothingLeftFindsNothing(t *testing.T) {
	f := newRunnerFixture(t)
	gone := proveGone(t, f.pool, f.schema, "orders", false)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{Schema: f.schema, Table: "orders"}, discarded)
	assert.True(t, discarded.Nothing())
}

// A cutover row's swap is read from the relation bearing the source's
// name. Here the swap committed and then the swapped-in table was dropped,
// so nothing bears the name: the catalog cannot say whether the swap
// committed, and neither the retained _old table nor anything else can be
// proven the run's to drop. The discard is refused as
// cutover-outcome-ambiguous and drops nothing.
func TestRunnerDiscardGoneRefusesACutoverRow(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.committedCutoverRow(t)
	old := schemachange.OldName(f.schema, "orders")
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseOutcomeAmbiguous, schemachange.RefusalCauseOf(err))
	assert.True(t, discarded.Nothing())
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the row is left as found")
	assert.True(t, f.relationExists(t, old), "the retained source is left as found")
}

// A cutover row and a table made under the name after the proof: the name
// is read again under the lock before the row's phase is judged, so the
// discard stops at the table, discarded under its shape proof, rather than
// refusing the row as though nothing bore the name.
func TestRunnerDiscardGoneStopsAtATableMadeAfterTheProofBeforeJudgingACutoverRow(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.committedCutoverRow(t)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY
		)`)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.ErrorIs(t, err, preflight.ErrRelationExists)
	assert.Empty(t, schemachange.RefusalCauseOf(err), "the table that exists is not judged as the cutover row")
	assert.True(t, discarded.Nothing())
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the row is left as found")
}

// A source renamed out of the way leaves its name unbound, as a drop does,
// but keeps what the run left on it: a quiesced run's write fence stays on
// orders_archived. The discard reads the source OID the row records, finds
// it under the new name, and is refused as resume-source-changed before
// anything is dropped, so the row that records the fence stands.
func TestRunnerDiscardGoneRefusesASourceRenamedAwayWithTheRunsFence(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `ALTER TABLE %s.orders RENAME TO orders_archived`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseResumeSourceChanged, schemachange.RefusalCauseOf(err))
	assert.True(t, discarded.Nothing())
	fenced, err := schemachange.WriteFencePresent(t.Context(), f.pool, f.schema, "orders_archived")
	require.NoError(t, err)
	assert.True(t, fenced, "the fence is still on the renamed table")
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, gone), "the shadow and the row that records the fence stand")
}

// The proof is time-of-check: a table made under the name after the proof
// was minted is read again under the lock, and the discard stops before
// dropping anything, since that table is discarded under its shape proof.
func TestRunnerDiscardGoneStopsAtATableMadeAfterTheProof(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY
		)`)

	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.ErrorIs(t, err, preflight.ErrRelationExists)
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, gone))
}

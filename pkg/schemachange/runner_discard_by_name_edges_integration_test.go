package schemachange_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here pin the edges of Runner.DiscardByName that the name
// alone decides: which table the name binds, how the call answers a lock
// it cannot take, and how a cutover row is judged once the table under
// the name has moved since the proof.

// Two schemas each hold an orders table with a quiesced run stopped in
// verifying. Discarding orders by name in one schema drops that run's
// shadow, fence, and row, and leaves the other schema's run as it stood:
// the name binds in the schema the call was handed, never by search_path.
func TestRunnerDiscardByNameLeavesTheSameNameInAnotherSchemaUntouched(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	other := f
	other.schema = testutil.NewSchema(t, f.pool)
	other.createOrders(t)
	for _, run := range []runnerFixture{f, other} {
		_, err := run.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
		require.ErrorIs(t, err, errStopHere)
	}
	otherShape := proveShape(t, f.pool, other.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, otherShape))

	discarded, proofs, err := discardByNameAfterProof(t, f)
	require.NoError(t, err)
	assert.Equal(t, 1, proofs)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		Shadow:     schemachange.ShadowName(f.schema, "orders"),
		WriteFence: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, proveShape(t, f.pool, f.schema, "orders", false)))
	assert.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, otherShape),
		"the other schema's run stands")
}

// A mixed-case name is the table's name as the catalog spells it, with
// no folding: "Orders" and orders are two tables. Each has a quiesced run
// stopped in verifying, made by
//
//	ALTER TABLE "Orders" DROP COLUMN note
//	ALTER TABLE orders DROP COLUMN note
//
// Discarding "Orders" by name drops its run's shadow, fence, and row under
// the shadow name derived from "Orders", and leaves orders' run standing.
func TestRunnerDiscardByNameDiscardsAMixedCaseNameAsSpelled(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.exec(t, `
		CREATE TABLE %s."Orders" (
			id   bigint PRIMARY KEY,
			note text
		)`)
	f.exec(t, `
		INSERT INTO %s."Orders" (id, note)
		SELECT g, 'note ' || g
		FROM generate_series(1, 2500) g`)
	_, err := f.run(t, "Orders", `ALTER TABLE %s."Orders" DROP COLUMN note`, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	_, err = f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	mixed := proveShape(t, f.pool, f.schema, "Orders", false)
	lower := proveShape(t, f.pool, f.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, mixed))

	r, err := schemachange.NewRunner(f.cfg, f.store, schemachange.RunOptions{})
	require.NoError(t, err)
	discarded, err := r.DiscardByName(t.Context(), f.pool, f.schema, "Orders")
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "Orders",
		RowPhase:   checkpoint.PhaseVerifying,
		Shadow:     schemachange.ShadowName(f.schema, "Orders"),
		WriteFence: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, mixed))
	assert.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, lower),
		"orders is another table, and its run stands")
}

// A table lock another session holds is answered at once with the
// lock-held error, after one proof: the call retries only a table that
// appeared or disappeared after its proof, never a lock, so it neither
// waits nor proves the name again. The stopped run stands, and once the
// lock is let go the same call discards it.
func TestRunnerDiscardByNameReturnsAHeldTableLockWithoutRetrying(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	lock := f.lock(t, "orders")

	discarded, proofs, err := discardByNameAfterProof(t, f)
	var held *dbconn.TableLockHeldError
	require.ErrorAs(t, err, &held)
	assert.Equal(t, f.schema, held.Schema)
	assert.Equal(t, "orders", held.Table)
	assert.Equal(t, 1, proofs, "a held lock is not retried")
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, shape))

	require.NoError(t, lock.Release(t.Context()))
	discarded, _, err = discardByNameAfterProof(t, f)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseVerifying, discarded.RowPhase)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
}

// A cutover row whose swap commits after the call's proof: the proof
// names the source, and by the time of the lock the shadow bears the
// name. Discard drops nothing under the stale shape, so the call proves
// the name again, now the swapped-in table, and the row is refused as
// restart-swap-committed: the change is past discarding, the row is left
// in cutover, and the retained source stands under its _old name.
func TestRunnerDiscardByNameRefusesASwapCommittedAfterItsProof(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	lock := f.lock(t, "orders")
	s := f.stageUnder(t, lock, "orders", restartAlter)
	f.saveCutoverRow(t, s)

	discarded, proofs, err := discardByNameAfterProof(t, f, func() {
		_, err := f.cutover(t, s, schemachange.CutoverOptions{})
		require.NoError(t, err)
		require.NoError(t, lock.Release(t.Context()))
	})
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseRestartSwapCommitted, schemachange.RefusalCauseOf(err))
	assert.Equal(t, 2, proofs, "the source's shape, then the swapped-in table's")
	assert.True(t, discarded.Nothing())
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the row is left as found")
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"), "the swapped-in table is live")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source stands")
}

// A cutover row whose swap committed, and then the swapped-in table
// dropped and a table made fresh under the name:
//
//	DROP TABLE orders CASCADE;
//	CREATE TABLE orders (id bigint PRIMARY KEY)
//
// The call proves the fresh table, but the source's name is borne by
// neither relation the row's proof records, so the catalog cannot say how
// the swap ended. The row is refused as cutover-outcome-ambiguous and
// nothing is dropped: the row stays in cutover, and the retained source
// stands under its _old name.
func TestRunnerDiscardByNameRefusesACutoverRowUnderAFreshTable(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.committedCutoverRow(t)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY
		)`)

	discarded, proofs, err := discardByNameAfterProof(t, f)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseOutcomeAmbiguous, schemachange.RefusalCauseOf(err))
	assert.Equal(t, 1, proofs)
	assert.True(t, discarded.Nothing())
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the row is left as found")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source stands")
}

package schemachange_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here drive Runner.DiscardByName: one call that proves the
// table by its name, its shape when it stands and its absence when it is
// gone, and discards under that proof. The proof is read before the table
// lock, so each test changes the table in that window, through the hook
// the call runs between the two, and checks that the one call still
// discards the run under the proof the table takes by the time of the
// lock. Every outcome is checked against the catalog and the checkpoint
// table, as the Runner.Discard tests check theirs.

// discardByNameAfterProof discards schema.orders by name with a fresh
// Runner over the fixture's store, running the nth change after the nth
// proof, and returns how many proofs the call took.
func discardByNameAfterProof(t *testing.T, f runnerFixture, changes ...func()) (schemachange.Discarded, int, error) {
	t.Helper()
	r, err := schemachange.NewRunner(f.cfg, f.store, schemachange.RunOptions{})
	require.NoError(t, err)
	proofs := 0
	schemachange.AfterDiscardProof(r, func() {
		proofs++
		if proofs <= len(changes) {
			changes[proofs-1]()
		}
	})
	discarded, err := r.DiscardByName(t.Context(), f.pool, f.schema, "orders")
	return discarded, proofs, err
}

// A quiesced run stopped in verifying, and then its table dropped, leaves
// the shadow and the row. The call proves the name gone, and before it
// takes the table lock a new table is made under the name:
//
//	CREATE TABLE orders (id bigint PRIMARY KEY)
//
// DiscardGone meets that table under the lock and drops nothing, so the
// call proves the name again, now the new table's shape, and discards the
// run with Discard: the shadow and the row go. The new table never carried
// the fence, so none is reported.
func TestRunnerDiscardByNameDiscardsATableMadeAfterTheGoneProofUnderItsShape(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, gone))

	discarded, proofs, err := discardByNameAfterProof(t, f, func() {
		f.exec(t, `
			CREATE TABLE %s.orders (
				id bigint PRIMARY KEY
			)`)
	})
	require.NoError(t, err)
	assert.Equal(t, 2, proofs, "the gone proof, then the shape proof of the table made after it")
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.schema,
		Table:    "orders",
		RowPhase: checkpoint.PhaseVerifying,
		Shadow:   schemachange.ShadowName(f.schema, "orders"),
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, proveShape(t, f.pool, f.schema, "orders", false)))
}

// A quiesced run stopped in verifying leaves the shadow, the write fence
// on the table, and the row. The call proves the table's shape, and before
// it takes the table lock the table is dropped:
//
//	DROP TABLE orders CASCADE
//
// which takes the fence with it. Discard reads the name again under the
// lock, finds nothing under it, and drops nothing, so the call proves the
// name again, now gone, and discards the run with DiscardGone: the shadow
// and the row go, and no fence is reported, since it went with the table.
func TestRunnerDiscardByNameDiscardsATableDroppedAfterTheShapeProofAsGone(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	require.Equal(t, leftoverState{Shadow: true, Fence: true, Row: true}, readLeftovers(t, f.pool, shape))

	discarded, proofs, err := discardByNameAfterProof(t, f, func() {
		f.exec(t, `DROP TABLE %s.orders CASCADE`)
	})
	require.NoError(t, err)
	assert.Equal(t, 2, proofs, "the shape proof, then the gone proof of the table dropped after it")
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.schema,
		Table:    "orders",
		RowPhase: checkpoint.PhaseVerifying,
		Shadow:   schemachange.ShadowName(f.schema, "orders"),
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, proveGone(t, f.pool, f.schema, "orders", false)))
}

// A shape proof describes the table it was proven on. The table dropped
// after the proof, with
//
//	DROP TABLE orders CASCADE
//
// leaves no table for the shape, so Discard, reading the name again under
// the lock, refuses as cutover-relation-replaced wrapping
// preflight.ErrTableNotFound before anything is dropped: the shadow and
// the row stand for a discard under the gone proof.
func TestRunnerDiscardRefusesAShapeWhoseTableWasDroppedAfterTheProof(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.ErrorIs(t, err, preflight.ErrTableNotFound)
	assert.Equal(t, schemachange.CauseRelationReplaced, schemachange.RefusalCauseOf(err))
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, shape))
}

// A shape proof describes the relation it was proven on, by OID. The table
// dropped and made again under its name after the proof, with
//
//	DROP TABLE orders CASCADE;
//	CREATE TABLE orders (id bigint PRIMARY KEY)
//
// is another relation, so Discard, reading the name again under the lock,
// refuses as cutover-relation-replaced before anything is dropped, and not
// as a table since dropped: the refusal does not wrap
// preflight.ErrTableNotFound. The shadow and the row stand.
func TestRunnerDiscardRefusesAShapeWhoseTableWasReplacedAfterTheProof(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY
		)`)

	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseRelationReplaced, schemachange.RefusalCauseOf(err))
	assert.NotErrorIs(t, err, preflight.ErrTableNotFound, "a table stands under the name")
	assert.True(t, discarded.Nothing())
	replaced := proveShape(t, f.pool, f.schema, "orders", false)
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, replaced))
}

// The same replacement inside DiscardByName's window, after the shape
// proof and before the lock: Discard drops nothing, so the call proves the
// name again, now the new table's shape, and discards the run under it.
// The fence went with the dropped table, so none is reported.
func TestRunnerDiscardByNameDiscardsATableReplacedAfterTheShapeProof(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)

	discarded, proofs, err := discardByNameAfterProof(t, f, func() {
		f.exec(t, `DROP TABLE %s.orders CASCADE`)
		f.exec(t, `
			CREATE TABLE %s.orders (
				id bigint PRIMARY KEY
			)`)
	})
	require.NoError(t, err)
	assert.Equal(t, 2, proofs, "the shape proof, then the shape proof of the table made in its place")
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.schema,
		Table:    "orders",
		RowPhase: checkpoint.PhaseVerifying,
		Shadow:   schemachange.ShadowName(f.schema, "orders"),
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, proveShape(t, f.pool, f.schema, "orders", false)))
}

// The table changes twice within one call: dropped after the shape proof,
// then, after the gone proof the call takes next, made again:
//
//	DROP TABLE orders CASCADE
//	CREATE TABLE orders (id bigint PRIMARY KEY)
//
// DiscardGone meets the new table under the lock and drops nothing. The
// call retries once only, so it returns that refusal as it stands,
// wrapping preflight.ErrRelationExists, and the shadow and the row stand
// for the next discard.
func TestRunnerDiscardByNameReturnsASecondChangeAsItStands(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)

	discarded, proofs, err := discardByNameAfterProof(t, f,
		func() { f.exec(t, `DROP TABLE %s.orders CASCADE`) },
		func() {
			f.exec(t, `
				CREATE TABLE %s.orders (
					id bigint PRIMARY KEY
				)`)
		})
	require.ErrorIs(t, err, preflight.ErrRelationExists)
	assert.Equal(t, 2, proofs, "one retry, not a third proof")
	assert.True(t, discarded.Nothing())
	assert.Equal(t, leftoverState{Shadow: true, Row: true}, readLeftovers(t, f.pool, proveShape(t, f.pool, f.schema, "orders", false)))
}

// A discard by name needs a pool and both names; without them it is an
// invariant violation before anything is read.
func TestRunnerDiscardByNameRequiresAPoolAndBothNames(t *testing.T) {
	f := newRunnerFixture(t)
	r, err := schemachange.NewRunner(f.cfg, f.store, schemachange.RunOptions{})
	require.NoError(t, err)
	for name, call := range map[string]func() (schemachange.Discarded, error){
		"no pool":   func() (schemachange.Discarded, error) { return r.DiscardByName(t.Context(), nil, f.schema, "orders") },
		"no schema": func() (schemachange.Discarded, error) { return r.DiscardByName(t.Context(), f.pool, "", "orders") },
		"no table":  func() (schemachange.Discarded, error) { return r.DiscardByName(t.Context(), f.pool, f.schema, "") },
	} {
		discarded, err := call()
		require.ErrorIs(t, err, schemachange.ErrInvariantViolation, name)
		assert.True(t, discarded.Nothing(), name)
	}
}

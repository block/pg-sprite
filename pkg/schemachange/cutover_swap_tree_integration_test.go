package schemachange_test

import (
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// cutoverTree gates a staged tree with every leaf's proof and swaps it in.
func (f shadowFixture) cutoverTree(t *testing.T, s stagedTree, opts schemachange.CutoverOptions) (schemachange.SwappedTable, error) {
	t.Helper()
	ready, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	return schemachange.Cutover(t.Context(), f.pool, s.lock, ready, nil, opts)
}

// indexOn returns the OID of the relation the index named index is on.
func (f shadowFixture) indexOn(t *testing.T, index string) uint32 {
	t.Helper()
	var on uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT ix.indrelid
		FROM pg_index ix
		JOIN pg_class ic ON ic.oid = ix.indexrelid
		JOIN pg_namespace n ON n.oid = ic.relnamespace
		WHERE n.nspname = $1 AND ic.relname = $2`, f.schema, index).Scan(&on))
	return on
}

// The swap of a tree renames the roots and then every partition at every
// depth, sub-partitioned events_high included, with its index, so after it
// events, its partitions, and their primary keys all name the shadow tree,
// whose note column is the text the change asked for and which holds every
// row the copy put there. The source tree keeps its rows under _old names,
// for DropOldTable (P8).
func TestCutoverSwapsAPartitionTreeAndEveryPartitionsName(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	partitions := map[string]uint32{"events_high": 0}
	for _, leaf := range s.built.Leaves() {
		partitions[leaf.SourceTable()] = leaf.ShadowOID()
	}
	partitions["events_high"] = f.relationOID(t, schemachange.ShadowName(f.schema, "events_high"))
	sources := map[string]uint32{}
	for name := range partitions {
		sources[name] = f.relationOID(t, name)
	}

	_, err := f.cutoverTree(t, s, schemachange.CutoverOptions{})
	require.NoError(t, err)

	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "events"), "events is the shadow root")
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, schemachange.OldName(f.schema, "events")), "the source root is retained under its old name")
	assert.Equal(t, s.built.ShadowOID(), f.indexOn(t, "events_pkey"))
	for name, shadowOID := range partitions {
		assert.Equal(t, shadowOID, f.relationOID(t, name), "%s is the shadow partition", name)
		assert.Equal(t, shadowOID, f.indexOn(t, name+"_pkey"), "%s_pkey is on the shadow partition", name)
		assert.Equal(t, sources[name], f.relationOID(t, schemachange.OldName(f.schema, name)), "%s's old name is the source partition", name)
	}
	assert.Equal(t, "text", f.columnType(t, "events", "note"))
	assert.Equal(t, "text", f.columnType(t, "events_high_b", "note"))
	var rows, lowRows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+f.schema+`.events`).Scan(&rows))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+f.schema+`.events_low`).Scan(&lowRows))
	assert.Equal(t, 3000, rows, "every row the copy put in the shadow tree")
	assert.Equal(t, 1000, lowRows, "events_low holds ids 0 to 999")
}

// A partition attached between the gate and the swap holds rows no leaf's
// copy read; the swap re-reads the tree under its lock, refuses it as
// drifted, and rolls back, leaving the source tree live and the shadow tree
// in place (P5).
func TestCutoverRefusesAPartitionAddedAfterTheGate(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	ready, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	f.exec(t, `
		CREATE TABLE %s.events_more PARTITION OF %s.events
			FOR VALUES FROM (3000) TO (4000)`)

	_, err = schemachange.Cutover(t.Context(), f.pool, s.lock, ready, nil, schemachange.CutoverOptions{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorIs(t, err, schemachange.ErrCutoverRolledBack)
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "events"), "the source tree is still live")
	assert.True(t, f.relationExists(t, s.built.ShadowTable()), "the shadow tree is kept")
}

// Only the swap's lock keeps a view from attaching to a partition, so the
// swap re-reads the tree's shape under it: a view created over events_low
// after the gate would follow the source partition to its old name, and
// the swap refuses it as a dependent view and rolls back (RF-2).
func TestCutoverRefusesAViewOverALeafCreatedAfterTheGate(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	ready, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	f.exec(t, `CREATE VIEW %s.events_low_v AS SELECT id, note FROM %s.events_low`)

	_, err = schemachange.Cutover(t.Context(), f.pool, s.lock, ready, nil, schemachange.CutoverOptions{})
	assert.Equal(t, preflight.CopySwapCauseDependentViews, preflight.CopySwapRefusalCauseOf(err))
	assert.ErrorIs(t, err, schemachange.ErrCutoverRolledBack)
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "events"), "the source tree is still live")
}

// The keys a leaf's pass left for the swap are compared on that leaf pair
// under the swap lock: events_low's proof leaves ids 1 to 3, the row with
// id 2 differs in its shadow leaf, and the swap refuses as carried-diverged,
// naming events_low, and rolls back with the source tree live (CO-1). The
// proof is a real one with its carried keys forged, as no quiesced pass
// leaves any.
func TestCutoverComparesTheKeysEachLeafsPassLeftForTheSwap(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	require.Equal(t, "events_low", s.leaves[0].Table())
	s.leaves[0] = carrying(t, s.leaves[0], 3)
	f.exec(t, `UPDATE %s.`+pgx.Identifier{s.leaves[0].Shadow()}.Sanitize()+` SET note = 'changed' WHERE id = 2`)

	_, err := f.cutoverTree(t, s, schemachange.CutoverOptions{})
	assert.Equal(t, schemachange.CauseCarriedDiverged, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "1 of the 3 keys the verification pass left for the swap differ between "+f.schema+".events_low")
	assert.ErrorIs(t, err, schemachange.ErrCutoverRolledBack)
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "events"), "the source tree is still live")
}

// A live pass proves its leaf only as of the position it settled against,
// so a tree with one leaf proven live needs a drain to apply the stream's
// changes since under the swap lock; without one the swap is refused before
// any connection opens (CO-1). The proof is a real one forged live, as the
// tree's live runner that mints such proofs is not built yet.
func TestCutoverRefusesATreeWithALiveLeafProofAndNoDrain(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	field := reflect.ValueOf(&s.leaves[1]).Elem().FieldByName("live")
	require.True(t, field.IsValid(), "checksum.VerifiedShadow has a live field")
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().SetBool(true)
	require.True(t, s.leaves[1].Live())

	_, err := f.cutoverTree(t, s, schemachange.CutoverOptions{})
	assert.Equal(t, schemachange.CauseCutoverUndrained, schemachange.RefusalCauseOf(err))
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "events"), "the source tree is still live")
}

// A session that reads one leaf by name holds ACCESS SHARE on that leaf and
// nothing on the root. The swap's wait outside the lock queue watches every
// partition under both roots, so it sees that reader and requests no lock
// while it holds, rather than queueing at the head of the tree's lock queue
// behind it with every later reader of the tree queued behind the swap.
func TestCutoverWaitsOnAReaderOfOneLeafOfTheTree(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.holdAccessShare(t, "events_high_a")

	_, err := f.cutoverTree(t, s, schemachange.CutoverOptions{
		Options:      schemachange.Options{LockTimeout: 100 * time.Millisecond},
		LockAttempts: 1,
	})
	require.ErrorIs(t, err, schemachange.ErrLockRetriesExhausted)
	var lingering *executor.LingeringHolderError
	assert.ErrorAs(t, err, &lingering, "the reader of events_high_a outlasted the wait, so no lock was requested")
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "events"), "the source tree is still live")
}

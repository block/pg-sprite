package schemachange

import (
	"errors"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootIndexPairing pairs the source root's indexes with the shadow root's
// as the gate would: ordersTree's root has one primary key and one plain
// index, so the primary keys pair and the plain indexes pair.
func (f shadowTreeFixture) rootIndexPairing(t *testing.T, tx pgx.Tx, tree shadowTree) DependentPairing {
	t.Helper()
	index := func(rootOID uint32, primary bool) string {
		var name string
		require.NoError(t, tx.QueryRow(t.Context(), `
			SELECT ic.relname FROM pg_index ix JOIN pg_class ic ON ic.oid = ix.indexrelid
			WHERE ix.indrelid = $1 AND ix.indisprimary = $2`, rootOID, primary).Scan(&name))
		return name
	}
	return DependentPairing{Pairs: []DependentPair{
		{Kind: DependentIndex, SourceName: index(tree.rootOID, true), ShadowName: index(tree.shadowRootOID, true)},
		{Kind: DependentIndex, SourceName: index(tree.rootOID, false), ShadowName: index(tree.shadowRootOID, false)},
	}}
}

// relationOID resolves name in the fixture schema, inside tx.
func (f shadowTreeFixture) relationOID(t *testing.T, tx pgx.Tx, name string) uint32 {
	t.Helper()
	oid, err := resolveRelation(t.Context(), tx, f.schema, name)
	require.NoError(t, err)
	return oid
}

// The swap's partition half gives every shadow partition, at every depth,
// the name its source partner held, and every index on it the name the
// source partition's index held, while the source partitions and their
// indexes take _old names: after it, orders_low and orders_low_pkey name
// the shadow's partition and index, so a query or tool that names a
// partition reaches the new tree.
func TestTreeRenamesGiveTheShadowPartitionsTheSourceNames(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	tx := f.begin(t)

	plan, err := planTreeRenames(t.Context(), tx, tree, f.rootIndexPairing(t, tx, tree))
	require.NoError(t, err)
	require.NoError(t, plan.confirmNamesFree(t.Context(), tx))
	require.NoError(t, plan.apply(t.Context(), tx))
	require.NoError(t, plan.confirm(t.Context(), tx))

	for _, p := range tree.partitions {
		assert.Equal(t, p.shadowOID, f.relationOID(t, tx, p.source), "%s names the shadow partition", p.source)
		assert.Equal(t, p.sourceOID, f.relationOID(t, tx, OldName(f.schema, p.source)), "%s's old name names the source partition", p.source)
		for _, index := range []string{p.source + "_pkey", p.source + "_note_idx"} {
			on, err := indexedRelation(t.Context(), tx, f.schema, index)
			require.NoError(t, err)
			assert.Equal(t, p.shadowOID, on, "%s is on the shadow partition", index)
			on, err = indexedRelation(t.Context(), tx, f.schema, OldDependentName(f.schema, p.source, index))
			require.NoError(t, err)
			assert.Equal(t, p.sourceOID, on, "%s's old name is on the source partition", index)
		}
	}
}

// An index whose root index the gated statement dropped has no partner on
// the shadow partitions: it takes its _old name and ends with the old tree,
// and its source name is left free, so no shadow index wears it.
func TestTreeRenamesRetireAPartitionIndexTheStatementDropped(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	tx := f.begin(t)
	pairing := f.rootIndexPairing(t, tx, tree)
	_, err := tx.Exec(t.Context(), "DROP INDEX "+pgx.Identifier{f.schema, pairing.Pairs[1].ShadowName}.Sanitize())
	require.NoError(t, err)
	pairing.Pairs = pairing.Pairs[:1]

	plan, err := planTreeRenames(t.Context(), tx, tree, pairing)
	require.NoError(t, err)
	require.NoError(t, plan.confirmNamesFree(t.Context(), tx))
	require.NoError(t, plan.apply(t.Context(), tx))
	require.NoError(t, plan.confirm(t.Context(), tx))

	on, err := indexedRelation(t.Context(), tx, f.schema, "orders_low_note_idx")
	require.NoError(t, err)
	assert.Zero(t, on, "no index wears the dropped index's name")
	sourceLow := f.relationOID(t, tx, OldName(f.schema, "orders_low"))
	on, err = indexedRelation(t.Context(), tx, f.schema, OldDependentName(f.schema, "orders_low", "orders_low_note_idx"))
	require.NoError(t, err)
	assert.Equal(t, sourceLow, on, "the dropped index stays on the retained partition under its old name")
}

// nameTakenDetail plans tree's renames in tx, requires the name check to
// refuse them as CauseNameTaken, and returns the refusal's detail.
func (f shadowTreeFixture) nameTakenDetail(t *testing.T, tx pgx.Tx, tree shadowTree) string {
	t.Helper()
	plan, err := planTreeRenames(t.Context(), tx, tree, f.rootIndexPairing(t, tx, tree))
	require.NoError(t, err)
	err = plan.confirmNamesFree(t.Context(), tx)
	refusal, ok := errors.AsType[*RefusalError](err)
	require.True(t, ok, "a refusal: %v", err)
	assert.Equal(t, CauseNameTaken, refusal.Cause)
	return refusal.Detail
}

// A relation already wearing the _old name a source partition must take
// is refused before any name moves, naming the taken name.
func TestTreeRenamesRefuseAnOldNameAlreadyTaken(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	taken := OldName(f.schema, "orders_rest")
	f.exec(t, `CREATE TABLE %s.`+taken+` (id bigint)`)
	tx := f.begin(t)

	assert.Equal(t, "names cutover assigns to the retained partitions in "+f.schema+" are already taken: "+taken, f.nameTakenDetail(t, tx, tree))
	assert.Equal(t, tree.partitions[2].sourceOID, f.relationOID(t, tx, "orders_rest"), "orders_rest keeps its name")
}

// planAfter builds ordersTree's shadow tree, runs ddl on the source tree,
// and returns what planning the renames under the swap's lock returns.
func (f shadowTreeFixture) planAfter(t *testing.T, ddl string) error {
	t.Helper()
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, ddl)
	tx := f.begin(t)
	_, err := planTreeRenames(t.Context(), tx, tree, f.rootIndexPairing(t, tx, tree))
	return err
}

// An index created on a partition after the shadow tree was built has no
// shadow counterpart: the swap would retire it with the old tree, taking
// its uniqueness with it. Planning the renames, under the swap's lock,
// refuses the partition as the build would have.
func TestTreeRenamesRefuseAnIndexCreatedOnAPartitionSinceTheBuild(t *testing.T) {
	f := newShadowTreeFixture(t)
	err := f.planAfter(t, `CREATE UNIQUE INDEX orders_low_region_uq ON %s.orders_low (region, id)`)

	requirePartitionLocal(t, err, "partition "+f.schema+".orders_low has index orders_low_region_uq; "+shadowTreeRemedy)
}

// An extended statistics object created on a partition since the build
// would stay on the retired partition too, so it is refused the same way.
func TestTreeRenamesRefuseStatisticsCreatedOnAPartitionSinceTheBuild(t *testing.T) {
	f := newShadowTreeFixture(t)
	err := f.planAfter(t, `CREATE STATISTICS orders_low_region_stats ON id, region FROM %s.orders_low`)

	requirePartitionLocal(t, err, "partition "+f.schema+".orders_low has statistics object orders_low_region_stats; "+shadowTreeRemedy)
}

// Renaming orders_low_pkey to its _old name renames the primary key
// constraint with it, and a CHECK the root gives every partition already
// wears that name on orders_low: the rename would fail with the server's
// duplicate-name error, so the plan refuses it first, naming the
// constraint and its partition, and nothing is renamed.
func TestTreeRenamesRefuseAnOldIndexNameAConstraintWears(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	taken := OldDependentName(f.schema, "orders_low", "orders_low_pkey")
	f.exec(t, `ALTER TABLE %s.orders ADD CONSTRAINT `+taken+` CHECK (id >= 0)`)
	tx := f.begin(t)

	assert.Equal(t, "names cutover assigns to the retained partitions in "+f.schema+" are already taken: "+
		taken+" on relation "+strconv.FormatUint(uint64(tree.partitions[0].sourceOID), 10), f.nameTakenDetail(t, tx, tree))
	on, err := indexedRelation(t.Context(), tx, f.schema, "orders_low_pkey")
	require.NoError(t, err)
	assert.Equal(t, tree.partitions[0].sourceOID, on, "orders_low_pkey keeps its name")
}

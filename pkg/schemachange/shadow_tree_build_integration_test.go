package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// eventsTree is events, partitioned by RANGE (id) on its bigint primary
// key: a leaf, and a sub-partitioned partition whose two leaves sit a level
// down, every leaf holding rows.
const eventsTree = `
	CREATE TABLE %s.events (
		id bigint PRIMARY KEY,
		note varchar(20) NOT NULL
	) PARTITION BY RANGE (id);
	CREATE TABLE %s.events_low PARTITION OF %s.events
		FOR VALUES FROM (0) TO (1000);
	CREATE TABLE %s.events_high PARTITION OF %s.events
		FOR VALUES FROM (1000) TO (3000)
		PARTITION BY RANGE (id);
	CREATE TABLE %s.events_high_a PARTITION OF %s.events_high
		FOR VALUES FROM (1000) TO (2000);
	CREATE TABLE %s.events_high_b PARTITION OF %s.events_high
		FOR VALUES FROM (2000) TO (3000);
	INSERT INTO %s.events (id, note)
		SELECT n, 'event ' || n FROM generate_series(0, 2999) AS n`

// proveTree mints the copy-and-swap proof for the tree rooted at table,
// under the leaf ceiling maxPartitions (zero for the default).
func (f shadowFixture) proveTree(t *testing.T, table string, maxPartitions int) preflight.CopySwapTarget {
	t.Helper()
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, table,
		preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk, MaxPartitions: maxPartitions})
	require.NoError(t, err)
	return target
}

// oid reads a relation's OID in the fixture schema.
func (f shadowFixture) oid(t *testing.T, table string) uint32 {
	t.Helper()
	var oid uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, pgx.Identifier{f.schema, table}.Sanitize()).Scan(&oid))
	return oid
}

// The tree's shadow build runs the user's statement on the shadow root,
// and PostgreSQL carries it to every shadow partition: ALTER COLUMN note
// TYPE text leaves each shadow leaf, the two a level down included, with a
// text column, while the source leaves keep varchar(20). The proof names
// the roots, and pairs each of the three leaves with its shadow leaf by
// the OIDs the catalog reports; events_high, which holds no rows, is no
// leaf. A leaf pair is what the copier takes: one copies events_low's
// thousand rows into its shadow leaf and no other.
func TestBuildShadowTreeRetypesEveryShadowLeaf(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")

	built, err := schemachange.BuildShadowTree(t.Context(), f.pool, lock, target,
		f.alter(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`), schemachange.Options{})
	require.NoError(t, err)

	shadowRoot := schemachange.ShadowName(f.schema, "events")
	assert.Equal(t, shadowRoot, built.ShadowTable())
	assert.Equal(t, f.oid(t, shadowRoot), built.ShadowOID())
	assert.Equal(t, []string{"id", "note"}, built.CopyColumns())

	var pairs [][2]string
	for _, leaf := range built.Leaves() {
		pairs = append(pairs, [2]string{leaf.SourceTable(), leaf.ShadowTable()})
		assert.Equal(t, f.oid(t, leaf.SourceTable()), leaf.SourceOID(), leaf.SourceTable())
		assert.Equal(t, f.oid(t, leaf.ShadowTable()), leaf.ShadowOID(), leaf.ShadowTable())
		assert.Equal(t, "text", f.columnType(t, leaf.ShadowTable(), "note"), leaf.ShadowTable())
		assert.Equal(t, "character varying(20)", f.columnType(t, leaf.SourceTable(), "note"), leaf.SourceTable())
	}
	assert.Equal(t, [][2]string{
		{"events_low", schemachange.ShadowName(f.schema, "events_low")},
		{"events_high_a", schemachange.ShadowName(f.schema, "events_high_a")},
		{"events_high_b", schemachange.ShadowName(f.schema, "events_high_b")},
	}, pairs)

	low := built.Leaves()[0]
	c, err := copier.NewCopier(target, low, lock, copier.Watermark{}, copier.Options{})
	require.NoError(t, err)
	require.NoError(t, c.Run(t.Context(), f.pool))
	var rows int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{f.schema, shadowRoot}.Sanitize()).Scan(&rows))
	assert.Equal(t, int64(1000), rows, "the copy of events_low lands its rows and no other leaf's")
}

// Each builder takes only its own kind of proof: BuildShadow refuses a
// tree's, whose root holds no rows, and BuildShadowTree a plain table's.
// Neither creates a shadow.
func TestShadowBuildersRefuseTheOtherKindOfProof(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			note varchar(20) NOT NULL
		)`)

	_, err := schemachange.BuildShadow(t.Context(), f.pool, f.lock(t, "events"), f.proveTree(t, "events", 0),
		f.alter(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`), schemachange.Options{})
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	assert.False(t, f.relationExists(t, schemachange.ShadowName(f.schema, "events")))

	_, err = schemachange.BuildShadowTree(t.Context(), f.pool, f.lock(t, "orders"), f.prove(t, "orders"),
		f.alter(t, `ALTER TABLE %s.orders ALTER COLUMN note TYPE text`), schemachange.Options{})
	require.ErrorIs(t, err, preflight.ErrNotPartitionTree)
	assert.False(t, f.relationExists(t, schemachange.ShadowName(f.schema, "orders")))
}

// The build rechecks the tree under its own transaction against the leaf
// ceiling the proof was minted under: a tree admitted with its three
// leaves under a ceiling of three, which gains a fourth before the build,
// is refused for its leaf count, and no shadow is left.
func TestBuildShadowTreeRefusesATreeThatOutgrewItsCeiling(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 3)
	f.exec(t, `
		CREATE TABLE %s.events_late PARTITION OF %s.events
			FOR VALUES FROM (3000) TO (4000)`)

	_, err := schemachange.BuildShadowTree(t.Context(), f.pool, f.lock(t, "events"), target,
		f.alter(t, `ALTER TABLE %s.events ALTER COLUMN note TYPE text`), schemachange.Options{})
	assert.Equal(t, preflight.CopySwapCausePartitionCount, preflight.CopySwapRefusalCauseOf(err))
	assert.False(t, f.relationExists(t, schemachange.ShadowName(f.schema, "events")))
}

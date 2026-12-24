package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// retypeNote is the schema change every test here builds the events tree's
// shadow for.
const retypeNote = `ALTER TABLE %s.events ALTER COLUMN note TYPE text`

// buildEventsTree builds the events tree's shadow under the lock and
// returns the proof the build minted.
func (f shadowFixture) buildEventsTree(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession) schemachange.BuiltShadow {
	t.Helper()
	built, err := schemachange.BuildShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	require.NoError(t, err)
	return built
}

// A resume's inspection of a shadow tree nothing changed derives the proof
// the build minted: the same roots, fingerprints, copy columns, and leaf
// pairs, so a resume continues each leaf where the build's run left it.
func TestInspectShadowTreeDerivesTheBuildsProof(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	built := f.buildEventsTree(t, target, lock)

	inspected, err := schemachange.InspectShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	require.NoError(t, err)
	assert.Equal(t, built.ShadowOID(), inspected.ShadowOID())
	assert.Equal(t, built.SourceFingerprint(), inspected.SourceFingerprint())
	assert.Equal(t, built.TargetFingerprint(), inspected.TargetFingerprint())
	assert.Equal(t, built.CopyColumns(), inspected.CopyColumns())
	assert.Equal(t, built.Leaves(), inspected.Leaves())
	assert.Len(t, inspected.Leaves(), 3)
}

// Partition maintenance on the source tree since the build is drift a
// resume must not continue over: a partition created under the root after
// the build has no shadow partition, so the inspection refuses the resume
// with partition-tree-drift, whose next step is a restart that builds a
// new shadow tree.
func TestInspectShadowTreeRefusesASourceTreeThatChanged(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	f.buildEventsTree(t, target, lock)
	f.exec(t, `
		CREATE TABLE %s.events_late PARTITION OF %s.events
			FOR VALUES FROM (3000) TO (4000)`)

	_, err := schemachange.InspectShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
}

// Each inspector takes only its own kind of proof, as each builder does:
// InspectShadow refuses a tree's, InspectShadowTree a plain table's.
func TestShadowInspectorsRefuseTheOtherKindOfProof(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			note varchar(20) NOT NULL
		)`)

	_, err := schemachange.InspectShadow(t.Context(), f.pool, f.lock(t, "events"), f.proveTree(t, "events", 0),
		f.alter(t, retypeNote), schemachange.Options{})
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)

	_, err = schemachange.InspectShadowTree(t.Context(), f.pool, f.lock(t, "orders"), f.prove(t, "orders"),
		f.alter(t, `ALTER TABLE %s.orders ALTER COLUMN note TYPE text`), schemachange.Options{})
	require.ErrorIs(t, err, preflight.ErrNotPartitionTree)
}

// Dropping a tree's shadow drops the shadow root, which takes every shadow
// partition with it, the two a level down included, and leaves the source
// tree and its rows alone.
func TestDropShadowDropsAShadowTree(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	built := f.buildEventsTree(t, target, lock)

	require.NoError(t, schemachange.DropShadow(t.Context(), f.pool, lock, target, schemachange.Options{}))
	assert.False(t, f.relationExists(t, built.ShadowTable()))
	for _, leaf := range built.Leaves() {
		assert.False(t, f.relationExists(t, leaf.ShadowTable()), leaf.ShadowTable())
	}
	var rows int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{f.schema, "events"}.Sanitize()).Scan(&rows))
	assert.Equal(t, int64(3000), rows)
}

// A table attached to the shadow root by hand is not a shadow this engine
// created, and dropping the root would drop it, so the drop refuses the
// whole shadow tree, naming the table, and leaves it in place.
func TestDropShadowRefusesAShadowTreeHoldingAForeignTable(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	built := f.buildEventsTree(t, target, lock)
	f.exec(t, `
		CREATE TABLE %s.archive (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	f.exec(t, `
		ALTER TABLE %s.`+built.ShadowTable()+`
			ATTACH PARTITION %s.archive FOR VALUES FROM (3000) TO (4000)`)

	err := schemachange.DropShadow(t.Context(), f.pool, lock, target, schemachange.Options{})
	assert.Equal(t, schemachange.CauseForeignRelation, schemachange.RefusalCauseOf(err))
	assert.True(t, f.relationExists(t, built.ShadowTable()))
	assert.True(t, f.relationExists(t, "archive"))
}

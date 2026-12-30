package schemachange_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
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

// builtEventsTree creates the events tree, proves it, and builds its
// shadow under the table's lock, returning the proof, the lock, and the
// build's proof.
func (f shadowFixture) builtEventsTree(t *testing.T) (preflight.CopySwapTarget, *dbconn.TableLockSession, schemachange.BuiltShadow) {
	t.Helper()
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	return target, lock, f.buildEventsTree(t, target, lock)
}

// requireResumeDrift inspects the events tree's shadow as a resume does
// and requires the resume refused as partition-tree-drift.
func (f shadowFixture) requireResumeDrift(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession) {
	t.Helper()
	_, err := schemachange.InspectShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
}

// requireDropRefused drops the events tree's shadow and requires the drop
// refused for a relation the engine did not create.
func (f shadowFixture) requireDropRefused(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession) {
	t.Helper()
	err := schemachange.DropShadow(t.Context(), f.pool, lock, target, schemachange.Options{})
	assert.Equal(t, schemachange.CauseForeignRelation, schemachange.RefusalCauseOf(err))
}

// A resume's inspection of a shadow tree nothing changed derives the proof
// the build minted: the same roots, fingerprints, copy columns, and leaf
// pairs, so a resume continues each leaf where the build's run left it.
func TestInspectShadowTreeDerivesTheBuildsProof(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)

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
	target, lock, _ := f.builtEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.events_late PARTITION OF %s.events
			FOR VALUES FROM (3000) TO (4000)`)

	f.requireResumeDrift(t, target, lock)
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
	target, lock, built := f.builtEventsTree(t)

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
	target, lock, built := f.builtEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.archive (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	f.exec(t, `
		ALTER TABLE %s.`+built.ShadowTable()+`
			ATTACH PARTITION %s.archive FOR VALUES FROM (3000) TO (4000)`)

	f.requireDropRefused(t, target, lock)
	assert.True(t, f.relationExists(t, built.ShadowTable()))
	assert.True(t, f.relationExists(t, "archive"))
}

// shadowLeafOf is the shadow leaf the build paired with the source leaf.
func shadowLeafOf(t *testing.T, built schemachange.BuiltShadow, source string) schemachange.LeafShadow {
	t.Helper()
	for _, leaf := range built.Leaves() {
		if leaf.SourceTable() == source {
			return leaf
		}
	}
	require.FailNow(t, "no leaf pairs "+source)
	return schemachange.LeafShadow{}
}

// A source partition dropped and created again under its name and bound
// since the build still pairs with its old shadow leaf: the inspection
// pairs by name, parent, bound, and key. Its leaf reports the new source
// OID beside the same shadow OID, which is what a resume compares with the
// pairs its build recorded to see that the copy in that shadow leaf came
// from another table.
func TestInspectShadowTreeReportsARecreatedPartitionsNewOID(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	f.exec(t, `
		DROP TABLE %s.events_low;
		CREATE TABLE %s.events_low PARTITION OF %s.events
			FOR VALUES FROM (0) TO (1000)`)

	inspected, err := schemachange.InspectShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	require.NoError(t, err)
	before, after := shadowLeafOf(t, built, "events_low"), shadowLeafOf(t, inspected, "events_low")
	assert.Equal(t, before.ShadowOID(), after.ShadowOID(), "the same shadow leaf")
	assert.NotEqual(t, before.SourceOID(), after.SourceOID(), "a new source leaf")
	assert.Equal(t, f.oid(t, "events_low"), after.SourceOID())
}

// A shadow leaf dropped since the build leaves its source leaf with no
// shadow to resume into, so the inspection refuses the resume as drift.
func TestInspectShadowTreeRefusesAShadowLeafThatWasDropped(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	f.exec(t, `DROP TABLE %s.`+shadowLeafOf(t, built, "events_low").ShadowTable())

	f.requireResumeDrift(t, target, lock)
}

// A shadow leaf detached and attached again under another bound than its
// source leaf's would hold the wrong rows, so the inspection refuses the
// resume as drift.
func TestInspectShadowTreeRefusesAShadowLeafUnderAnotherBound(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	leaf := shadowLeafOf(t, built, "events_low").ShadowTable()
	f.exec(t, `
		ALTER TABLE %s.`+built.ShadowTable()+` DETACH PARTITION %s.`+leaf+`;
		ALTER TABLE %s.`+built.ShadowTable()+` ATTACH PARTITION %s.`+leaf+`
			FOR VALUES FROM (0) TO (500)`)

	f.requireResumeDrift(t, target, lock)
}

// A table from another schema attached to the shadow root by hand is
// drift the resume names and refuses, rather than a fault with no cause:
// the inspection lists the shadow tree as the catalog has it and judges
// what it finds.
func TestInspectShadowTreeRefusesATableFromAnotherSchemaOnTheShadowRoot(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	other := testutil.NewSchema(t, f.pool)
	f.exec(t, `
		CREATE TABLE `+other+`.stray (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	f.exec(t, `
		ALTER TABLE %s.`+built.ShadowTable()+`
			ATTACH PARTITION `+other+`.stray FOR VALUES FROM (3000) TO (4000)`)

	f.requireResumeDrift(t, target, lock)
}

// A table attached by hand as the DEFAULT partition of a sub-partitioned
// shadow partition, a level below the shadow root, would go with the drop
// too, so the drop refuses it as it refuses one on the root.
func TestDropShadowRefusesAForeignTableUnderASubPartitionedShadowPartition(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, _ := f.builtEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.archive (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	f.exec(t, `
		ALTER TABLE %s.`+schemachange.ShadowName(f.schema, "events_high")+`
			ATTACH PARTITION %s.archive DEFAULT`)

	f.requireDropRefused(t, target, lock)
	assert.True(t, f.relationExists(t, "archive"))
}

// A shadow partition another role owns is not one the build created under
// the proof's owner, so the drop refuses the tree and leaves it in place.
func TestDropShadowRefusesAShadowPartitionAnotherRoleOwns(t *testing.T) {
	f, role := newShadowFixtureWithRole(t)
	target, lock, built := f.builtEventsTree(t)
	f.exec(t, `ALTER TABLE %s.`+shadowLeafOf(t, built, "events_low").ShadowTable()+` OWNER TO `+role)

	f.requireDropRefused(t, target, lock)
	assert.True(t, f.relationExists(t, built.ShadowTable()))
}

// A table wearing a shadow's name, in the tree's schema and owned by the
// proof's owner, attached to the shadow root by hand, is told apart by the
// transaction that attached it: the build attached every shadow partition
// in its one transaction. The drop refuses it.
func TestDropShadowRefusesAShadowNamedTableAttachedByHand(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	impostor := schemachange.ShadowName(f.schema, "orders")
	f.exec(t, `
		CREATE TABLE %s.`+impostor+` (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	f.exec(t, `
		ALTER TABLE %s.`+built.ShadowTable()+`
			ATTACH PARTITION %s.`+impostor+` FOR VALUES FROM (3000) TO (4000)`)

	f.requireDropRefused(t, target, lock)
	assert.True(t, f.relationExists(t, impostor))
}

// A shadow leaf moved to another schema since the build no longer pairs
// with its source leaf in the tree's schema, so the resume is refused as
// drift, with its --restart remedy, rather than as a fault with no cause.
func TestInspectShadowTreeRefusesAShadowLeafMovedToAnotherSchema(t *testing.T) {
	f := newShadowFixture(t)
	target, lock, built := f.builtEventsTree(t)
	other := testutil.NewSchema(t, f.pool)
	f.exec(t, `ALTER TABLE %s.`+shadowLeafOf(t, built, "events_low").ShadowTable()+` SET SCHEMA `+other)

	f.requireResumeDrift(t, target, lock)
}

// A grant on a source partition since the build leaves its shadow leaf
// without it, which the swap would carry to the live table, so the resume
// is refused as the build refuses a partition whose grants differ.
func TestInspectShadowTreeRefusesAPartitionGrantedSinceTheBuild(t *testing.T) {
	f, role := newShadowFixtureWithRole(t)
	target, lock, _ := f.builtEventsTree(t)
	f.exec(t, `GRANT SELECT ON %s.events_low TO `+role)

	_, err := schemachange.InspectShadowTree(t.Context(), f.pool, lock, target, f.alter(t, retypeNote), schemachange.Options{})
	assert.Equal(t, schemachange.CauseShadowPartitionLocal, schemachange.RefusalCauseOf(err))
}

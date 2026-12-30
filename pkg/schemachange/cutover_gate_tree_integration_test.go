package schemachange_test

import (
	"math"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// stagedTree is the events tree carried through its shadow build, the copy
// of every leaf, and one verification pass per leaf, under one lock.
type stagedTree struct {
	staged
	leaves []checksum.VerifiedShadow
}

// stageEventsTree builds the events tree's shadow for retypeNote, copies
// each of its three leaves into its shadow leaf, and verifies each leaf
// pair, returning everything the tree gate needs.
func (f shadowFixture) stageEventsTree(t *testing.T) stagedTree {
	t.Helper()
	return f.stageEventsTreeAfter(t, "")
}

// stageEventsTreeAfter is stageEventsTree with ddl run on the source tree
// before the build.
func (f shadowFixture) stageEventsTreeAfter(t *testing.T, ddl string) stagedTree {
	t.Helper()
	f.exec(t, eventsTree)
	if ddl != "" {
		f.exec(t, ddl)
	}
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	built := f.buildEventsTree(t, target, lock)
	s := stagedTree{staged: staged{target: target, lock: lock, built: built}}
	for _, leaf := range built.Leaves() {
		c, err := copier.NewCopier(target, leaf, lock, copier.Watermark{}, copier.Options{Workers: 2, Chunker: gateChunks})
		require.NoError(t, err)
		require.NoError(t, c.Run(t.Context(), f.pool), leaf.SourceTable())
		v, err := checksum.NewVerifier(target, leaf, lock, checksum.Options{Chunker: gateChunks})
		require.NoError(t, err)
		outcome, err := v.Check(t.Context(), f.pool, copier.NewWatermark(math.MaxInt64), checksum.DivergenceAbort)
		require.NoError(t, err, leaf.SourceTable())
		verified, minted := outcome.VerifiedShadow()
		require.True(t, minted, "a clean complete pass over %s mints its verified shadow", leaf.SourceTable())
		s.leaves = append(s.leaves, verified)
	}
	require.Len(t, s.leaves, 3, "events_low, events_high_a, and events_high_b")
	return s
}

// gateTree runs the tree gate over a staged tree with the given leaf proofs.
func (f shadowFixture) gateTree(t *testing.T, s stagedTree, leaves []checksum.VerifiedShadow) (schemachange.CutoverReady, error) {
	t.Helper()
	return schemachange.GateCutoverTree(t.Context(), f.pool, s.lock, s.built, leaves, schemachange.Options{})
}

// A statistics target set on the root without ONLY reaches every
// partition, and the build sets it on the shadow root the same way, so
// each shadow partition has what its source partition has and its parent
// gives it: the build admits the tree and the gate passes it, with the
// shadow of events_low carrying the target too.
func TestGateCutoverTreePassesATreeWhosePartitionsShareTheRootsStatisticsTarget(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTreeAfter(t, `ALTER TABLE %s.events ALTER COLUMN note SET STATISTICS 500`)

	_, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	var target int
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT attstattarget FROM pg_attribute
		WHERE attrelid = $1 AND attname = 'note'`, f.relationOID(t, schemachange.ShadowName(f.schema, "events_low"))).Scan(&target))
	assert.Equal(t, 500, target)
}

// A tree whose every leaf was copied and verified passes the gate, which
// pairs the roots' indexes by definition as it does a plain table's: the
// primary key on events pairs with the shadow root's.
func TestGateCutoverTreePassesATreeWithEveryLeafVerified(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)

	ready, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	require.Len(t, ready.Indexes().Pairs, 1)
	assert.Equal(t, "events_pkey", ready.Indexes().Pairs[0].SourceName)
}

// The roots hold no rows, so a tree is proven only by a verified proof for
// every leaf pair the build proved, each one once: a missing leaf, a leaf
// proven twice, and a plain table's proof are each refused as unverified
// before any catalog read (CO-1).
func TestGateCutoverTreeRefusesProofsThatDoNotCoverEveryLeafOnce(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.createOrders(t)
	orders := f.stage(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`)

	t.Run("a leaf with no proof", func(t *testing.T) {
		_, err := f.gateTree(t, s, s.leaves[1:])
		assert.Equal(t, schemachange.CauseCutoverUnverified, schemachange.RefusalCauseOf(err))
		assert.ErrorContains(t, err, "no verified shadow proof for leaves of "+f.schema+".events: "+s.leaves[0].Table())
	})
	t.Run("a leaf proven twice", func(t *testing.T) {
		_, err := f.gateTree(t, s, append([]checksum.VerifiedShadow{s.leaves[0]}, s.leaves...))
		assert.Equal(t, schemachange.CauseCutoverUnverified, schemachange.RefusalCauseOf(err))
		assert.ErrorContains(t, err, "a second verified shadow proof for leaf "+f.schema+"."+s.leaves[0].Table())
	})
	t.Run("a plain table's proof", func(t *testing.T) {
		_, err := f.gateTree(t, s, append(s.leaves, orders.verified))
		assert.Equal(t, schemachange.CauseCutoverUnverified, schemachange.RefusalCauseOf(err))
		assert.ErrorContains(t, err, "verified shadow proof for "+f.schema+".orders into "+orders.verified.Shadow()+" is not for a leaf pair")
	})
}

// The swap compares every key the leaves' passes left for it under one
// ACCESS EXCLUSIVE lock on the whole tree, so the leaves together may leave
// no more than one pass may: three leaves each within the bound but past it
// between them are refused. Each proof is one the verifier could mint, so
// the refusal is write load to verify again after, not an invariant
// violation.
func TestGateCutoverTreeRefusesLeavesCarryingMoreKeysBetweenThemThanAPassMayLeave(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	each := checksum.MaxCarryKeys/3 + 1
	leaves := make([]checksum.VerifiedShadow, len(s.leaves))
	for i, leaf := range s.leaves {
		leaves[i] = carrying(t, leaf, each)
	}

	_, err := f.gateTree(t, s, leaves)
	assert.Equal(t, schemachange.CauseCutoverCarryExceeded, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "verified shadow proofs leave 1026 keys")
}

// A partition created under the source root after the build holds rows no
// leaf's copy read, so the gate refuses the tree as drifted (ST-6).
func TestGateCutoverTreeRefusesAPartitionAddedAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.events_more PARTITION OF %s.events
			FOR VALUES FROM (3000) TO (4000)`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "events_more added")
}

// shadowOf names the shadow of the events tree's relation table, quoted
// and qualified for the fixture's DDL.
func (f shadowFixture) shadowOf(table string) string {
	return "%s." + pgx.Identifier{schemachange.ShadowName(f.schema, table)}.Sanitize()
}

// A table attached to the shadow root after the build holds rows no leaf
// proof covers, and the swap would bring them live, so the gate refuses
// the tree as drifted (ST-6) though the source tree is unchanged.
func TestGateCutoverTreeRefusesAPartitionAddedToTheShadowTreeAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.events_extra PARTITION OF `+f.shadowOf("events")+`
			FOR VALUES FROM (3000) TO (4000)`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "shadow partition "+f.schema+".events_extra pairs no partition of the tree")
}

// A shadow leaf renamed after the build no longer wears the name its pair
// gives it, so the rename plan would name a relation that is not there;
// the gate refuses the tree as drifted.
func TestGateCutoverTreeRefusesAShadowPartitionRenamedAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `ALTER TABLE `+f.shadowOf("events_low")+` RENAME TO events_low_moved`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "partition "+f.schema+".events_low has no shadow partition")
}

// A shadow leaf dropped and created again under its name and bound pairs
// by name, but it is not the relation its leaf proof verified, and it is
// empty, so the gate refuses it by its OID.
func TestGateCutoverTreeRefusesAShadowPartitionReplacedAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `
		DROP TABLE `+f.shadowOf("events_low")+`;
		CREATE TABLE `+f.shadowOf("events_low")+` PARTITION OF `+f.shadowOf("events")+`
			FOR VALUES FROM (0) TO (1000)`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "shadow partition "+f.schema+"."+schemachange.ShadowName(f.schema, "events_low")+" is relation")
}

// The swap gives each source partition its _old name; a relation already
// wearing that name would fail the rename under the lock, so the gate
// refuses it first (ST-5).
func TestGateCutoverTreeRefusesWhenAPartitionsOldNameIsTaken(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `CREATE TABLE %s.`+pgx.Identifier{schemachange.OldName(f.schema, "events_high_a")}.Sanitize()+` (id bigint)`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CauseNameTaken, schemachange.RefusalCauseOf(err))
}

// Each gate takes the proofs of its own kind: a tree's shadow is gated by
// GateCutoverTree, one proof per leaf, and a plain table's by GateCutover.
func TestGateCutoverAndGateCutoverTreeRefuseTheOthersProof(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.createOrders(t)
	orders := f.stage(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`)

	_, err := schemachange.GateCutover(t.Context(), f.pool, s.lock, s.built, s.leaves[0], schemachange.Options{})
	assert.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	_, err = schemachange.GateCutoverTree(t.Context(), f.pool, orders.lock, orders.built, []checksum.VerifiedShadow{orders.verified}, schemachange.Options{})
	assert.ErrorIs(t, err, preflight.ErrNotPartitionTree)
}

// A unique index created on one source partition after the build is one its
// shadow partition does not have, and the swap would leave the live
// partition without it, so the gate refuses the tree as the build refuses
// a partition-local index (ST-5).
func TestGateCutoverTreeRefusesAnIndexAddedToAPartitionAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `CREATE UNIQUE INDEX events_low_id_note ON %s.events_low (id, note)`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CauseShadowPartitionLocal, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "partition "+f.schema+".events_low has index events_low_id_note")
}

// Row-level security enabled on one source partition after the build is
// not on its shadow partition, so the gate refuses the tree.
func TestGateCutoverTreeRefusesRowSecurityEnabledOnAPartitionAfterTheBuild(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.exec(t, `ALTER TABLE %s.events_high_a ENABLE ROW LEVEL SECURITY`)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CauseShadowPartitionLocal, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "partition "+f.schema+".events_high_a has row-level security")
}

// A grant on one source partition after the build is not on its shadow
// partition, so the gate refuses the tree rather than swap in a partition
// that lost it.
func TestGateCutoverTreeRefusesAPartitionGrantedAfterTheBuild(t *testing.T) {
	f, role := newShadowFixtureWithRole(t)
	s := f.stageEventsTree(t)
	f.exec(t, `GRANT SELECT ON %s.events_low TO `+role)

	_, err := f.gateTree(t, s, s.leaves)
	assert.Equal(t, schemachange.CauseShadowPartitionLocal, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "partition "+f.schema+".events_low has grants that differ")
}

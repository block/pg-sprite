package copier_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// partitionShadow is one partition pair of a tree's copy: a source
// partition and its shadow partition, with the OIDs read from the catalog.
// The tree's shadow builder does not hand pairs out yet, so the test reads
// them from a shadow tree it builds the way the builder does.
type partitionShadow struct {
	schema, source, shadow string
	sourceOID, shadowOID   uint32
}

func (s partitionShadow) Schema() string                 { return s.schema }
func (s partitionShadow) SourceTable() string            { return s.source }
func (s partitionShadow) ShadowTable() string            { return s.shadow }
func (s partitionShadow) SourceOID() uint32              { return s.sourceOID }
func (s partitionShadow) ShadowOID() uint32              { return s.shadowOID }
func (s partitionShadow) CopyColumns() []string          { return []string{"id", "note"} }
func (s partitionShadow) Conversions() map[string]string { return nil }
func (s partitionShadow) ConversionFingerprint() string  { return "" }

// createEventsTree builds events, partitioned by RANGE (id), with a leaf
// and a sub-partitioned partition whose two leaves sit a level down, all
// holding rows 0..2999, and the shadow tree beside it: the same columns,
// key, and bounds under _shadow_ names, created as the tree's shadow
// builder creates it, empty.
func (f copierFixture) createEventsTree(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.events_low PARTITION OF %s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %s.events_high PARTITION OF %s.events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.events_high_a PARTITION OF %s.events_high FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `CREATE TABLE %s.events_high_b PARTITION OF %s.events_high FOR VALUES FROM (2000) TO (3000)`)
	f.exec(t, `
		INSERT INTO %s.events (id, note)
		SELECT n, 'event ' || n FROM generate_series(0, 2999) AS n`)

	f.exec(t, `
		CREATE TABLE %s._shadow_events (LIKE %s.events INCLUDING ALL)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s._shadow_events_low PARTITION OF %s._shadow_events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %s._shadow_events_high PARTITION OF %s._shadow_events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s._shadow_events_high_a PARTITION OF %s._shadow_events_high FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `CREATE TABLE %s._shadow_events_high_b PARTITION OF %s._shadow_events_high FOR VALUES FROM (2000) TO (3000)`)
}

// proveTree mints the copy-and-swap proof for the tree rooted at table.
func (f copierFixture) proveTree(t *testing.T, table string) preflight.CopySwapTarget {
	t.Helper()
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, table, preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	require.True(t, target.Tree())
	return target
}

// pair reads the OIDs of source and shadow and returns them as a pair.
func (f copierFixture) pair(t *testing.T, source, shadow string) partitionShadow {
	t.Helper()
	p := partitionShadow{schema: f.schema, source: source, shadow: shadow}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid, $2::regclass::oid`,
		pgx.Identifier{f.schema, source}.Sanitize(), pgx.Identifier{f.schema, shadow}.Sanitize()).Scan(&p.sourceOID, &p.shadowOID))
	return p
}

// copyPair runs one copier over the pair from the watermark, with small
// chunks so each partition takes several.
func (f copierFixture) copyPair(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession, pair partitionShadow, from copier.Watermark) (*copier.Copier, error) {
	t.Helper()
	c, err := copier.NewCopier(target, pair, lock, from, copier.Options{
		Workers: 3,
		Chunker: copier.ChunkerOptions{InitialRows: 64, MinRows: 64, MaxRows: 64},
	})
	if err != nil {
		return nil, err
	}
	return c, c.Run(t.Context(), f.pool)
}

func (f copierFixture) assertPairConverged(t *testing.T, pair partitionShadow) {
	t.Helper()
	testutil.AssertConverged(t, f.pool,
		testutil.RelationRef{Schema: f.schema, Table: pair.source},
		testutil.RelationRef{Schema: f.schema, Table: pair.shadow},
		testutil.ConvergeOptions{})
}

// A tree is copied one leaf at a time, each by a copier of its own that
// cuts its chunks from the source leaf and writes into the shadow leaf
// directly: every shadow leaf ends up holding its source leaf's rows and
// no other, the leaves a level down included, and each copier finishes
// with its watermark at the largest key, the frontier a checkpoint keeps
// per partition.
func TestCopierCopiesATreeOneLeafAtATime(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")

	for _, leaf := range []string{"events_low", "events_high_a", "events_high_b"} {
		pair := f.pair(t, leaf, "_shadow_"+leaf)
		c, err := f.copyPair(t, target, lock, pair, copier.Watermark{})
		require.NoError(t, err, leaf)
		assert.True(t, c.Position().Watermark.Complete(), leaf)
		f.assertPairConverged(t, pair)
	}
	assert.Equal(t, int64(3000), f.count(t, "_shadow_events", "true"), "the shadow tree holds every row once")
}

// A resumed leaf clears its own shadow leaf above the watermark and
// nothing else: a stale row the earlier run left above the watermark in
// the shadow leaf is replaced by the source's, while the rows another
// leaf's copy already landed, whose keys all lie above this leaf's, stay
// where they are. A clear through the shadow root would have removed them.
func TestCopierResumesALeafWithoutTouchingTheOtherLeaves(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")
	high := f.pair(t, "events_high_a", "_shadow_events_high_a")
	_, err := f.copyPair(t, target, lock, high, copier.Watermark{})
	require.NoError(t, err)

	f.exec(t, `
		INSERT INTO %s._shadow_events_low (id, note)
		SELECT n, 'event ' || n FROM generate_series(0, 499) AS n`)
	f.exec(t, `INSERT INTO %s._shadow_events_low (id, note) VALUES (800, 'stale')`)

	low := f.pair(t, "events_low", "_shadow_events_low")
	_, err = f.copyPair(t, target, lock, low, copier.NewWatermark(499))
	require.NoError(t, err)
	f.assertPairConverged(t, low)
	f.assertPairConverged(t, high)
	assert.Equal(t, int64(1000), f.count(t, "_shadow_events_high_a", "true"), "the other leaf's landed rows are untouched")
}

// A shadow leaf bounded otherwise than its source is another leaf's
// counterpart, refused before the copy writes or clears anything. Here
// _shadow_events_high_a already holds events_high_a's 1000 rows, and the
// mispaired copy of the emptied events_low would otherwise clear them all
// and then finish with nothing to insert, so no bound check on an insert
// would ever fire.
func TestCopierRefusesAMispairedShadowLeafBeforeClearing(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")
	_, err := f.copyPair(t, target, lock, f.pair(t, "events_high_a", "_shadow_events_high_a"), copier.Watermark{})
	require.NoError(t, err)

	f.exec(t, `DELETE FROM %s.events_low`)
	_, err = f.copyPair(t, target, lock, f.pair(t, "events_low", "_shadow_events_high_a"), copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "the two leaves have different bounds")
	assert.Equal(t, int64(1000), f.count(t, "_shadow_events_high_a", "true"), "the shadow leaf kept its rows")
}

// A tree's copy cuts its chunks from the source leaf, not from the root:
// with another leaf of the tree locked by another session, a cut that read
// the root would wait on that leaf until lock_timeout, while the copy of
// events_low reads nothing but events_low.
func TestCopierCutsFromTheLeafNotTheRoot(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) })
	_, err = tx.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{f.schema, "events_high_a"}.Sanitize()+" IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	_, err = f.copyPair(t, target, lock, f.pair(t, "events_low", "_shadow_events_low"), copier.Watermark{})
	require.NoError(t, err)
	assert.Equal(t, int64(1000), f.count(t, "_shadow_events_low", "true"))
}

// The table lock is keyed on the root's name, so a root renamed since the
// proof would let a run under its new name take a lock of its own over the
// same leaves. The copy refuses once the proven name stops naming the
// proven root: when the name is free, and when another table now holds it.
// The leaves are untouched by the rename, and nothing is copied.
func TestCopierRefusesATreeWhoseRootWasRenamed(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")
	pair := f.pair(t, "events_low", "_shadow_events_low")

	f.exec(t, `ALTER TABLE %s.events RENAME TO events_renamed`)
	_, err := f.copyPair(t, target, lock, pair, copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "the proven name is free: %v", err)

	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		)`)
	_, err = f.copyPair(t, target, lock, pair, copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "the proven name is another table: %v", err)
	assert.Equal(t, int64(0), f.count(t, "_shadow_events_low", "true"))
}

// Each half of a pair is checked on its own, for pairs bounded alike so
// the bound comparison does not refuse them first. Two more trees give the
// shapes: other_events has a leaf bounded as events_low is and one bounded
// as the sub-partitioned events_high is, and spare_events has a
// sub-partitioned partition bounded as events_low is. A source outside the
// proven tree, a source that is partitioned rather than a leaf, and a
// shadow that is partitioned rather than a leaf are each refused, and
// nothing is written into the shadow side.
func TestCopierRefusesEachWrongHalfOfAPair(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.other_events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.other_events_low PARTITION OF %s.other_events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `CREATE TABLE %s.other_events_high PARTITION OF %s.other_events FOR VALUES FROM (1000) TO (3000)`)
	f.exec(t, `
		CREATE TABLE %s.spare_events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `
		CREATE TABLE %s.spare_events_low PARTITION OF %s.spare_events
			FOR VALUES FROM (0) TO (1000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.spare_events_low_all PARTITION OF %s.spare_events_low FOR VALUES FROM (0) TO (1000)`)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")
	for _, p := range []struct{ source, shadow, why string }{
		{"other_events_low", "_shadow_events_low", "the source is not under the proven root"},
		{"events_high", "other_events_high", "the source is partitioned, not a leaf"},
		{"events_low", "spare_events_low", "the shadow is partitioned, not a leaf"},
	} {
		_, err := f.copyPair(t, target, lock, f.pair(t, p.source, p.shadow), copier.Watermark{})
		assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "%s: %v", p.why, err)
		assert.Equal(t, int64(0), f.count(t, p.shadow, "true"), p.why)
	}
}

// A tree's copy refuses a pair that is not a leaf of the tree and its
// shadow: a shadow pairing the root, which holds no rows, before any
// connection opens; and, from the write's own transaction, a source that is
// itself partitioned, a source detached from the tree, and a "shadow" that
// is another leaf of the source tree, which the copy and the resume clear
// would otherwise write into. Nothing is written in any of them.
func TestCopierRefusesAPairThatIsNotALeafAndItsShadow(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")

	_, err := f.copyPair(t, target, lock, f.pair(t, "events", "_shadow_events"), copier.Watermark{})
	assert.Equal(t, copier.CauseShadowMismatch, copier.RefusalCauseOf(err), "the root holds no rows")

	_, err = f.copyPair(t, target, lock, f.pair(t, "events_high", "_shadow_events_high"), copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "a sub-partitioned partition is another level, not a leaf")
	assert.Equal(t, int64(0), f.count(t, "_shadow_events_high", "true"))

	// Resumed, the copy would first clear the "shadow" above the watermark,
	// deleting the live leaf's rows 2000..2999.
	_, err = f.copyPair(t, target, lock, f.pair(t, "events_high_a", "events_high_b"), copier.NewWatermark(1499))
	assert.Equal(t, copier.CauseShadowMismatch, copier.RefusalCauseOf(err), "a leaf of the source tree is never a shadow: the caller paired it")
	assert.Equal(t, int64(1000), f.count(t, "events_high_b", "true"), "the live leaf kept every row")

	pair := f.pair(t, "events_low", "_shadow_events_low")
	f.exec(t, `ALTER TABLE %s.events DETACH PARTITION %s.events_low`)
	_, err = f.copyPair(t, target, lock, pair, copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "a detached leaf's rows are no longer the tree's")
	assert.Equal(t, int64(0), f.count(t, "_shadow_events_low", "true"))
}

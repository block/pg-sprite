package copier_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

// A row the shadow leaf's bound does not admit fails the chunk: the server
// checks a partition's constraint on a direct insert into it, so a pair
// whose bounds disagree lands nothing rather than rows in the wrong place.
func TestCopierFailsARowTheShadowLeafsBoundRefuses(t *testing.T) {
	f := newCopierFixture(t)
	f.createEventsTree(t)
	target := f.proveTree(t, "events")
	lock := f.lock(t, "events")

	_, err := f.copyPair(t, target, lock, f.pair(t, "events_low", "_shadow_events_high_a"), copier.Watermark{})
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "got %v", err)
	assert.Equal(t, "23514", pgErr.Code, "check_violation: the row is outside the shadow partition's bound")
	assert.Equal(t, int64(0), f.count(t, "_shadow_events_high_a", "true"))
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
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "a leaf of the source tree is never a shadow")
	assert.Equal(t, int64(1000), f.count(t, "events_high_b", "true"), "the live leaf kept every row")

	pair := f.pair(t, "events_low", "_shadow_events_low")
	f.exec(t, `ALTER TABLE %s.events DETACH PARTITION %s.events_low`)
	_, err = f.copyPair(t, target, lock, pair, copier.Watermark{})
	assert.Equal(t, copier.CauseRelationReplaced, copier.RefusalCauseOf(err), "a detached leaf's rows are no longer the tree's")
	assert.Equal(t, int64(0), f.count(t, "_shadow_events_low", "true"))
}

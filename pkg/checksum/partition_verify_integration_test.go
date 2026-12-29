package checksum_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// treePair is one pair of a partition tree: a source partition and its
// shadow partition, or the two roots, with the OIDs read from the catalog.
// The tree's shadow builder does not hand pairs out yet, so the tests read
// them from a shadow tree they build the way the builder does.
type treePair struct {
	schema, source, shadow string
	sourceOID, shadowOID   uint32
}

func (p treePair) Schema() string                 { return p.schema }
func (p treePair) SourceTable() string            { return p.source }
func (p treePair) ShadowTable() string            { return p.shadow }
func (p treePair) SourceOID() uint32              { return p.sourceOID }
func (p treePair) ShadowOID() uint32              { return p.shadowOID }
func (p treePair) CopyColumns() []string          { return []string{"id", "note"} }
func (p treePair) Conversions() map[string]string { return nil }
func (p treePair) ConversionFingerprint() string  { return "" }

// leafChunkRows cuts every pass over a tree's leaf into hundred-row chunks.
var leafChunkRows = copier.ChunkerOptions{InitialRows: 100, MinRows: 100, MaxRows: 100}

// treeLeaves are the events tree's leaves, each with its shadow leaf.
var treeLeaves = []string{"events_low", "events_high_a", "events_high_b"}

// createEventsTree builds events, partitioned by RANGE (id), with a leaf
// holding 1000 rows and a sub-partitioned partition whose two leaves, a
// level down, hold 500 and 1500; and the shadow tree beside it, with the
// same columns, key, and bounds under _shadow_ names.
func (f verifierFixture) createEventsTree(t *testing.T) {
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
	f.exec(t, `CREATE TABLE %s.events_high_a PARTITION OF %s.events_high FOR VALUES FROM (1000) TO (1500)`)
	f.exec(t, `CREATE TABLE %s.events_high_b PARTITION OF %s.events_high FOR VALUES FROM (1500) TO (3000)`)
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
	f.exec(t, `CREATE TABLE %s._shadow_events_high_a PARTITION OF %s._shadow_events_high FOR VALUES FROM (1000) TO (1500)`)
	f.exec(t, `CREATE TABLE %s._shadow_events_high_b PARTITION OF %s._shadow_events_high FOR VALUES FROM (1500) TO (3000)`)
}

// pair reads the OIDs of source and shadow and returns them as a pair.
func (f verifierFixture) pair(t *testing.T, source, shadow string) treePair {
	t.Helper()
	p := treePair{schema: f.schema, source: source, shadow: shadow}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid, $2::regclass::oid`,
		pgx.Identifier{f.schema, source}.Sanitize(), pgx.Identifier{f.schema, shadow}.Sanitize()).Scan(&p.sourceOID, &p.shadowOID))
	return p
}

// prepareTree creates the events tree, proves its root, locks it, and
// copies every leaf into its shadow leaf, one copier per leaf.
func (f verifierFixture) prepareTree(t *testing.T) (preflight.CopySwapTarget, *dbconn.TableLockSession) {
	t.Helper()
	f.createEventsTree(t)
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, "events", preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	lock := f.lock(t, "events")
	for _, leaf := range treeLeaves {
		c, err := copier.NewCopier(target, f.pair(t, leaf, "_shadow_"+leaf), lock, copier.Watermark{}, copier.Options{Workers: 2, Chunker: leafChunkRows})
		require.NoError(t, err)
		require.NoError(t, c.Run(t.Context(), f.pool))
	}
	return target, lock
}

// checkLeaf runs one pass over a leaf pair under policy.
func (f verifierFixture) checkLeaf(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession, leaf string, policy checksum.DivergencePolicy) (checksum.Outcome, error) {
	t.Helper()
	v, err := checksum.NewVerifier(target, f.pair(t, leaf, "_shadow_"+leaf), lock, checksum.Options{Chunker: leafChunkRows})
	require.NoError(t, err)
	return v.Check(t.Context(), f.pool, copier.NewWatermark(math.MaxInt64), policy)
}

// A tree is verified one leaf at a time: each pass cuts its chunks from its
// own source leaf, so a leaf of 500 rows takes five hundred-row chunks and
// one of 1500 takes fifteen, plus the empty chunk open above the last key
// that ends every pass, where cutting from the root's 3000 rows would take
// thirty-one; and each clean pass mints a verified shadow naming its pair.
func TestVerifierChecksATreeOneLeafAtATime(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)

	for leaf, rows := range map[string]int64{"events_low": 1000, "events_high_a": 500, "events_high_b": 1500} {
		outcome, err := f.checkLeaf(t, target, lock, leaf, checksum.DivergenceAbort)
		require.NoError(t, err, leaf)
		assert.True(t, outcome.Clean(), leaf)
		assert.Equal(t, rows, outcome.Report.Rows, leaf)
		assert.Equal(t, int(rows/100)+1, outcome.Report.Chunks, "%s is cut into its own hundred-row chunks", leaf)
		verified, ok := outcome.VerifiedShadow()
		require.True(t, ok, leaf)
		assert.Equal(t, leaf, verified.Table())
		assert.Equal(t, "_shadow_"+leaf, verified.Shadow())
	}
}

// A difference in one shadow leaf is found by that leaf's pass, in the
// chunk holding the changed key, and a repair pass recopies that chunk
// from the source leaf into the shadow leaf; the other leaves' passes read
// clean throughout.
func TestVerifierFindsAndRepairsADifferenceInOneLeaf(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	f.exec(t, `UPDATE %s._shadow_events_high_a SET note = 'corrupted' WHERE id = 1250`)

	_, err := f.checkLeaf(t, target, lock, "events_high_a", checksum.DivergenceAbort)
	var divergence *checksum.DivergenceError
	require.ErrorAs(t, err, &divergence)
	assert.ErrorContains(t, err, "partition events_high_a", "the refusal names the leaf whose pass found it")
	require.Len(t, divergence.Report.Mismatches, 1)
	chunk := divergence.Report.Mismatches[0].Chunk
	assert.True(t, chunk.Lower() <= 1250 && 1250 <= chunk.Upper(), "the mismatch [%d, %d] holds key 1250", chunk.Lower(), chunk.Upper())
	for _, leaf := range []string{"events_low", "events_high_b"} {
		outcome, err := f.checkLeaf(t, target, lock, leaf, checksum.DivergenceAbort)
		require.NoError(t, err, leaf)
		assert.True(t, outcome.Clean(), leaf)
	}

	outcome, err := f.checkLeaf(t, target, lock, "events_high_a", checksum.DivergenceRepair)
	require.NoError(t, err)
	assert.Len(t, outcome.Repairs, 1)
	outcome, err = f.checkLeaf(t, target, lock, "events_high_a", checksum.DivergenceAbort)
	require.NoError(t, err)
	assert.True(t, outcome.Clean(), "the repaired leaf reads clean")
	var note string
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT note FROM "+pgx.Identifier{f.schema, "_shadow_events_high_a"}.Sanitize()+" WHERE id = 1250").Scan(&note))
	assert.Equal(t, "event 1250", note)
}

// The root of a tree holds no rows, so a verifier for its root pair is
// refused before any pass: a tree is verified one partition at a time.
func TestVerifierRefusesATreesRootPair(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)

	_, err := checksum.NewVerifier(target, f.pair(t, "events", "_shadow_events"), lock, checksum.Options{Chunker: leafChunkRows})
	require.ErrorIs(t, err, checksum.ErrInvariantViolation)
}

// A leaf detached from the tree after its copy no longer holds the tree's
// rows, so a clean read of it would vouch for nothing the swap serves: the
// pass refuses it in its first guarded transaction, and mints no proof.
func TestVerifierRefusesALeafDetachedFromTheTree(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	f.exec(t, `ALTER TABLE %s.events DETACH PARTITION %s.events_low`)

	outcome, err := f.checkLeaf(t, target, lock, "events_low", checksum.DivergenceAbort)
	require.ErrorIs(t, err, checksum.ErrInvariantViolation)
	var divergence *checksum.DivergenceError
	assert.False(t, errors.As(err, &divergence), "the refusal is not a finding about the rows")
	assertNoProofs(t, outcome)
}

// A shadow that is another leaf of the source tree is no shadow: a repair
// would delete and recopy live rows of that leaf. Pairing events_low with
// events_high_a, whose rows all differ from it, under the repair policy is
// refused before any read, and every leaf keeps the rows it held.
func TestVerifierRefusesAShadowLeafOfTheSourceTree(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)

	err := f.repairRefused(t, target, lock, f.pair(t, "events_low", "events_high_a"))
	assert.ErrorContains(t, err, "is a partition of the tree rooted at")
}

// A shadow leaf detached from the shadow tree is no partition of another
// tree, so the swap would not carry it: the pass refuses to read or repair
// it, and neither tree's rows change.
func TestVerifierRefusesAShadowLeafDetachedFromItsTree(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	f.exec(t, `ALTER TABLE %s._shadow_events DETACH PARTITION %s._shadow_events_low`)

	err := f.repairRefused(t, target, lock, f.pair(t, "events_low", "_shadow_events_low"))
	assert.ErrorContains(t, err, "is not a leaf partition of another tree")
}

// A shadow leaf bounded as its source is, under a parent bounded otherwise,
// is another leaf's counterpart: other_events_high holds 1000 to 2000
// where events_high holds 1000 to 3000, so its leaf of 1000 to 1500 is
// refused as events_high_a's shadow before any read, and its rows stay
// empty.
func TestVerifierRefusesAShadowLeafWhoseParentIsBoundedOtherwise(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	f.exec(t, `
		CREATE TABLE %s.other_events (LIKE %s.events INCLUDING ALL)
			PARTITION BY RANGE (id)`)
	f.exec(t, `
		CREATE TABLE %s.other_events_high PARTITION OF %s.other_events
			FOR VALUES FROM (1000) TO (2000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.other_events_high_a PARTITION OF %s.other_events_high FOR VALUES FROM (1000) TO (1500)`)

	err := f.repairRefused(t, target, lock, f.pair(t, "events_high_a", "other_events_high_a"))
	assert.ErrorContains(t, err, "is not bounded as source")
}

// repairRefused runs a repairing pass over pair, requires it to refuse
// with ErrInvariantViolation, no repair or proof, and no row of the source
// tree or of the pair's shadow changed, and returns the refusal for the
// caller to check why.
func (f verifierFixture) repairRefused(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession, pair treePair) error {
	t.Helper()
	before := f.rowSums(t, append(slices.Clone(treeLeaves), pair.shadow))

	v, err := checksum.NewVerifier(target, pair, lock, checksum.Options{Chunker: leafChunkRows})
	require.NoError(t, err)
	outcome, err := v.Check(t.Context(), f.pool, copier.NewWatermark(math.MaxInt64), checksum.DivergenceRepair)
	require.ErrorIs(t, err, checksum.ErrInvariantViolation)
	assert.Empty(t, outcome.Repairs)
	assertNoProofs(t, outcome)
	assert.Equal(t, before, f.rowSums(t, append(slices.Clone(treeLeaves), pair.shadow)), "no row of the source tree or the shadow changed")
	return err
}

// rowSums reads each of tables' row count and key sum.
func (f verifierFixture) rowSums(t *testing.T, tables []string) map[string][2]int64 {
	t.Helper()
	sums := map[string][2]int64{}
	for _, table := range tables {
		var rows, keys int64
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT count(*), coalesce(sum(id), 0) FROM "+pgx.Identifier{f.schema, table}.Sanitize()).Scan(&rows, &keys))
		sums[table] = [2]int64{rows, keys}
	}
	return sums
}

// The table lock is keyed on the root's name, so every guarded transaction
// holds the root alone under that name until it ends. A rename tried while
// a repair recopies a chunk of events_high_a waits behind the pass until
// its own lock_timeout refuses it, and the repair completes.
func TestVerifierHoldsATreesRootAgainstARenameDuringARepair(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	f.exec(t, `UPDATE %s._shadow_events_high_a SET note = 'corrupted' WHERE id = 1250`)
	var renameErr error
	pool := f.poolHookedBeforeStatement(t, "INSERT INTO", func() { renameErr = f.tryRenameRoot(t) })

	v, err := checksum.NewVerifier(target, f.pair(t, "events_high_a", "_shadow_events_high_a"), lock, checksum.Options{Chunker: leafChunkRows})
	require.NoError(t, err)
	outcome, err := v.Check(t.Context(), pool, copier.NewWatermark(math.MaxInt64), checksum.DivergenceRepair)
	require.NoError(t, err)
	assert.Len(t, outcome.Repairs, 1)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, renameErr, &pgErr, "the rename ran while the repair held the root")
	assert.Equal(t, "55P03", pgErr.Code, "the rename waited behind the pass until lock_not_available")
}

// tryRenameRoot renames events, waiting at most a short lock_timeout for
// its lock, and rolls the rename back whatever happens.
func (f verifierFixture) tryRenameRoot(t *testing.T) error {
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		return err
	}
	defer func() { assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) }()
	if _, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '200ms'"); err != nil {
		return err
	}
	_, err = tx.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{f.schema, "events"}.Sanitize()+" RENAME TO events_renamed")
	return err
}

// touchEventsLow is the statement that keeps an events_low row changing:
// %s is the fixture schema and $1 the keys.
const touchEventsLow = `
	UPDATE %s.events_low
	SET note = note || '.'
	WHERE id = ANY($1::bigint[])`

// A live pass over a leaf pair leaves the keys it could not judge for the
// swap, as it does for a plain table. If that leaf is detached before the
// swap compares them, its rows are no longer rows the swap serves: under
// the swap's lock on both leaves, the compare refuses (ST-6) instead of
// reading them.
func TestCompareCarriedRefusesALeafDetachedFromTheTree(t *testing.T) {
	f := newVerifierFixture(t)
	target, lock := f.prepareTree(t)
	pair := f.pair(t, "events_low", "_shadow_events_low")
	verified := f.leaveForSwap(t, target, pair, lock, touchEventsLow, 7)
	assert.Equal(t, "events_low", verified.Table())

	f.exec(t, `ALTER TABLE %s.events DETACH PARTITION %s.events_low`)
	tx := f.stilled(t, pair)
	_, err := checksum.CompareCarried(t.Context(), tx, target, pair, verified)
	require.ErrorIs(t, err, checksum.ErrInvariantViolation)
	assert.ErrorContains(t, err, "(ST-6)")
}

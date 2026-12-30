package applier_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// treePair is the shadow proof of one pair of a partition tree: the roots,
// which the flusher writes through, or a leaf and its shadow leaf, which a
// copier copies. The tree's shadow builder does not hand pairs out yet, so
// the test reads them from a shadow tree it builds the way the builder does.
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

// leafCopiers reports each leaf's copy position from the copier of that
// leaf, by source leaf name. A copier that has not run reports the zero
// Position, and one that has returned keeps its finished Position.
type leafCopiers map[string]*copier.Copier

func (l leafCopiers) LeafPositions() applier.LeafPositions {
	out := make(applier.LeafPositions, len(l))
	for leaf, c := range l {
		out[leaf] = c.Position()
	}
	return out
}

// treeFixture is one database on a cluster that decodes WAL, holding the
// events tree in its own schema.
type treeFixture struct {
	cfg    dbconn.Config
	pool   *pgxpool.Pool
	schema string
}

func newTreeFixture(t *testing.T) treeFixture {
	t.Helper()
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical", walSenderTimeout)
	cfg := dbconn.Config{URL: testutil.NewDatabase(t, serverURL), MaxConns: 16}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := treeFixture{cfg: cfg, pool: pool, schema: "tree"}
	f.exec(t, `CREATE SCHEMA %[1]s`)
	return f
}

// exec runs sql with every %[1]s replaced by the fixture's quoted schema.
func (f treeFixture) exec(t *testing.T, sql string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(sql, pgx.Identifier{f.schema}.Sanitize()))
	require.NoError(t, err)
}

// createEventsTree builds events, partitioned by RANGE (id), with a leaf
// and a sub-partitioned partition whose two leaves sit a level down, holding
// a row at every even id from 0 to 2998, so a test can move a row onto an
// odd id without colliding; and the shadow tree beside it, empty, with the
// same columns, key, and bounds under _shadow_ names.
func (f treeFixture) createEventsTree(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s.events_high_a PARTITION OF %[1]s.events_high FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `CREATE TABLE %[1]s.events_high_b PARTITION OF %[1]s.events_high FOR VALUES FROM (2000) TO (3000)`)
	f.exec(t, `
		INSERT INTO %[1]s.events (id, note)
		SELECT n, 'event ' || n FROM generate_series(0, 2998, 2) AS n`)

	f.exec(t, `
		CREATE TABLE %[1]s._shadow_events (LIKE %[1]s.events INCLUDING ALL)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s._shadow_events_low PARTITION OF %[1]s._shadow_events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %[1]s._shadow_events_high PARTITION OF %[1]s._shadow_events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s._shadow_events_high_a PARTITION OF %[1]s._shadow_events_high FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `CREATE TABLE %[1]s._shadow_events_high_b PARTITION OF %[1]s._shadow_events_high FOR VALUES FROM (2000) TO (3000)`)
}

// pair reads the OIDs of source and shadow and returns them as a pair.
func (f treeFixture) pair(t *testing.T, source, shadow string) treePair {
	t.Helper()
	p := treePair{schema: f.schema, source: source, shadow: shadow}
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid, $2::regclass::oid`,
		pgx.Identifier{f.schema, source}.Sanitize(), pgx.Identifier{f.schema, shadow}.Sanitize()).Scan(&p.sourceOID, &p.shadowOID))
	return p
}

// treeRun is what a tree's catch-up runs on: the root's proof, the lock on
// the source root, the tree's stream from a fresh slot, and the flusher
// that writes through the shadow root.
type treeRun struct {
	target  preflight.CopySwapTarget
	lock    *dbconn.TableLockSession
	stream  *decode.Stream
	flusher *applier.Flusher
}

// openTreeRun proves the events tree's root, takes its lock, creates its
// slot, opens the stream with the leaves the run reads, and makes the
// flusher for the shadow root. Cleanups close each in turn.
func (f treeFixture) openTreeRun(t *testing.T) treeRun {
	t.Helper()
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, "events",
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)

	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })
	slot, err := decode.CreateSlot(t.Context(), f.cfg, f.pool, target)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		assert.NoError(t, slot.Close(ctx))
		assert.NoError(t, decode.DropSlot(ctx, f.cfg, f.pool, slot.Name()))
	})
	runLeaves, err := decode.ReadTreeLeaves(t.Context(), f.pool, target)
	require.NoError(t, err)
	stream, err := decode.OpenTreeStream(t.Context(), f.cfg, f.pool, runLeaves, slot.ConsistentPoint())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stream.Close(context.WithoutCancel(t.Context()))) })

	flusher, err := applier.NewFlusher(target, f.pair(t, "events", "_shadow_events"), lock, applier.Options{})
	require.NoError(t, err)
	return treeRun{target: target, lock: lock, stream: stream, flusher: flusher}
}

// treeLeaves are the events tree's leaves, in the order the test copies them.
var treeLeaves = []string{"events_low", "events_high_a", "events_high_b"}

// A tree's catch-up judges every change against its own leaf's copy while
// the leaves are copied one at a time, and flushes through the shadow root,
// which routes each image to its shadow leaf. Between copies the test
// changes rows in a leaf already copied (flushed), in the leaf about to be
// copied and the ones after it (discarded, since their copy reads them),
// moves rows between leaves (each half judged in its own leaf) and within
// one, while a background writer updates rows across the tree so some
// changes meet in-flight chunks. Each step waits for the catch-up to confirm
// past its changes before the next leaf's copy starts, so every change is
// judged while the leaves after it are still uncopied. Once the writes stop
// and the catch-up confirms past them, every shadow leaf holds exactly its
// source leaf's rows.
func TestTreeCatchupConvergesEveryLeafWhileTheLeavesAreCopiedInTurn(t *testing.T) {
	f := newTreeFixture(t)
	f.createEventsTree(t)
	run := f.openTreeRun(t)
	target, lock, stream, flusher := run.target, run.lock, run.stream, run.flusher
	leaves := leafCopiers{}
	for _, leaf := range treeLeaves {
		c, err := copier.NewCopier(target, f.pair(t, leaf, "_shadow_"+leaf), lock, copier.Watermark{}, copier.Options{
			Workers: 2,
			Chunker: copier.ChunkerOptions{InitialRows: 32, MinRows: 32, MaxRows: 32},
		})
		require.NoError(t, err)
		leaves[leaf] = c
	}

	// One position cannot judge a tree's keys, so the plain catch-up
	// refuses the tree's flusher.
	_, err := applier.NewCatchup(stream, flusher, leaves["events_low"], applier.CatchupOptions{})
	require.ErrorIs(t, err, applier.ErrInvariantViolation)

	catchup, err := applier.NewTreeCatchup(stream, flusher, leaves, applier.CatchupOptions{})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- catchup.Run(ctx, f.pool) }()
	t.Cleanup(cancel)

	writer := startTreeWriter(t, f)

	// Nothing copied yet: every change is in a leaf the copy has not
	// reached, so each is discarded and read by its leaf's copy.
	f.exec(t, `UPDATE %[1]s.events SET note = 'before any copy' WHERE id IN (2, 1502, 2502)`)
	f.exec(t, `UPDATE %[1]s.events SET id = 2701 WHERE id = 4`)
	f.exec(t, `INSERT INTO %[1]s.events (id, note) VALUES (1001, 'inserted before any copy')`)
	awaitTreeConfirmed(t, f, catchup, done)
	require.NoError(t, leaves["events_low"].Run(t.Context(), f.pool))

	// events_low is copied: its changes flush, the other leaves' are
	// discarded. Row 8 moves from events_low to events_high_b: the delete
	// flushes and the insert is discarded.
	f.exec(t, `UPDATE %[1]s.events SET note = 'after events_low' WHERE id IN (6, 1504)`)
	f.exec(t, `UPDATE %[1]s.events SET id = 2703 WHERE id = 8`)
	f.exec(t, `INSERT INTO %[1]s.events (id, note) VALUES (901, 'inserted after events_low')`)
	f.exec(t, `DELETE FROM %[1]s.events WHERE id = 2104`)
	awaitTreeConfirmed(t, f, catchup, done)
	require.NoError(t, leaves["events_high_a"].Run(t.Context(), f.pool))

	// Row 2800 moves from the uncopied events_high_b into events_low: the
	// delete is discarded and the insert flushes. Row 1508 moves within the
	// copied events_high_a, a key move judged in one leaf.
	f.exec(t, `UPDATE %[1]s.events SET id = 21 WHERE id = 2800`)
	f.exec(t, `UPDATE %[1]s.events SET id = 1509 WHERE id = 1508`)
	f.exec(t, `UPDATE %[1]s.events SET note = 'after events_high_a' WHERE id IN (1506, 2506)`)
	f.exec(t, `DELETE FROM %[1]s.events WHERE id = 12`)
	awaitTreeConfirmed(t, f, catchup, done)
	require.NoError(t, leaves["events_high_b"].Run(t.Context(), f.pool))

	// Every leaf is copied: every change flushes.
	f.exec(t, `UPDATE %[1]s.events SET note = 'after every copy' WHERE id IN (14, 1510, 2508)`)
	f.exec(t, `UPDATE %[1]s.events SET id = 11 WHERE id = 2510`)
	f.exec(t, `DELETE FROM %[1]s.events WHERE id = 1512`)

	writer.stop(t)
	awaitTreeConfirmed(t, f, catchup, done)
	for _, leaf := range treeLeaves {
		testutil.AssertConverged(t, f.pool,
			testutil.RelationRef{Schema: f.schema, Table: leaf},
			testutil.RelationRef{Schema: f.schema, Table: "_shadow_" + leaf},
			testutil.ConvergeOptions{})
	}

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// treeWriter updates random rows across the whole tree until stopped, so
// changes keep arriving in every leaf while each is copied.
type treeWriter struct {
	quit chan struct{}
	once sync.Once
	wg   sync.WaitGroup
	err  error
}

func startTreeWriter(t *testing.T, f treeFixture) *treeWriter {
	t.Helper()
	w := &treeWriter{quit: make(chan struct{})}
	update := fmt.Sprintf(`UPDATE %s.events SET note = $2 WHERE id = $1`, pgx.Identifier{f.schema}.Sanitize())
	w.wg.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-w.quit:
				return
			default:
			}
			id := 2 * rand.Int64N(1500)
			if _, err := f.pool.Exec(t.Context(), update, id, fmt.Sprintf("writer %d", n)); err != nil {
				w.err = fmt.Errorf("update row %d: %w", id, err)
				return
			}
		}
	})
	t.Cleanup(w.halt)
	return w
}

// stop halts the writer and requires that none of its updates failed.
func (w *treeWriter) stop(t *testing.T) {
	t.Helper()
	w.halt()
	require.NoError(t, w.err)
}

// halt stops the writer and waits for it, once, so a test that fails
// before stop does not leave it running until the test's context ends.
func (w *treeWriter) halt() {
	w.once.Do(func() { close(w.quit) })
	w.wg.Wait()
}

// awaitTreeConfirmed waits for the catch-up to confirm past the server's
// write position as read now: every change committed before it is then in
// the shadow or was discarded as one a leaf's copy reads itself.
func awaitTreeConfirmed(t *testing.T, f treeFixture, catchup *applier.Catchup, done chan error) {
	t.Helper()
	end := currentWALLSN(t, f)
	treeCatchupRun{catchup, done}.awaitStatus(t, "confirm past "+end.String(), func(s applier.Status) bool {
		return s.Confirmed >= end && s.WALEnd >= end
	})
}

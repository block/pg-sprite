package schemachange_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// swapEventsTree stages the events tree, swaps its shadow in, and returns
// the staged tree with the swap's proof.
func (f shadowFixture) swapEventsTree(t *testing.T) (stagedTree, schemachange.SwappedTable) {
	t.Helper()
	s := f.stageEventsTree(t)
	swapped, err := f.cutoverTree(t, s, schemachange.CutoverOptions{})
	require.NoError(t, err)
	return s, swapped
}

// oldName is the quoted, schema-qualified _old name of a source relation.
func (f shadowFixture) oldName(name string) string {
	return pgx.Identifier{f.schema, schemachange.OldName(f.schema, name)}.Sanitize()
}

// The drop of a swapped tree's retained root takes every retained partition
// with it, at every depth, sub-partitioned events_high included, and leaves
// the live tree and its 3000 rows untouched (D9).
func TestDropOldTableDropsAPartitionTreesRetainedSource(t *testing.T) {
	f := newShadowFixture(t)
	s, swapped := f.swapEventsTree(t)

	require.NoError(t, schemachange.DropOldTable(t.Context(), f.pool, s.lock, swapped, schemachange.Options{}))

	for _, name := range []string{"events", "events_low", "events_high", "events_high_a", "events_high_b"} {
		assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, name)), "%s's retained source is dropped", name)
	}
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "events"))
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{f.schema, "events"}.Sanitize()).Scan(&rows))
	assert.Equal(t, 3000, rows)
}

// A table attached under the retained root after the swap would be dropped
// with it, its rows copied nowhere, so the drop is refused and nothing is
// dropped (ST-6).
func TestDropOldTableRefusesATableAttachedUnderTheRetainedTree(t *testing.T) {
	f := newShadowFixture(t)
	s, swapped := f.swapEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.events_archive (
			id bigint PRIMARY KEY,
			note varchar(20) NOT NULL
		)`)
	f.exec(t, `INSERT INTO %s.events_archive VALUES (3500, 'kept')`)
	f.exec(t, `ALTER TABLE `+f.oldName("events")+` ATTACH PARTITION %s.events_archive FOR VALUES FROM (3000) TO (4000)`)

	err := schemachange.DropOldTable(t.Context(), f.pool, s.lock, swapped, schemachange.Options{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, f.schema+".events_archive")
	assert.True(t, f.relationExists(t, "events_archive"), "the attached table is not dropped")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "events")), "the retained tree is not dropped")
}

// A partition of the retained tree whose DETACH PARTITION ... CONCURRENTLY
// was cancelled stays under the root with its detach pending; the operator
// was keeping it as a table of its own, and dropping the root would drop
// it, so the drop is refused (ST-6). The detach is cancelled by its
// statement timeout while a repeatable-read reader of the tree holds a
// snapshot it must wait out.
func TestDropOldTableRefusesARetainedPartitionWithADetachPending(t *testing.T) {
	f := newShadowFixture(t)
	s, swapped := f.swapEventsTree(t)
	reader, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	released := false
	release := func() {
		if !released {
			released = true
			assert.NoError(t, reader.Rollback(context.WithoutCancel(t.Context())))
		}
	}
	t.Cleanup(release)
	_, err = reader.Exec(t.Context(), `SELECT count(*) FROM `+f.oldName("events"))
	require.NoError(t, err)
	conn, err := f.pool.Acquire(t.Context())
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `SET statement_timeout = '500ms'`)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `ALTER TABLE `+f.oldName("events")+` DETACH PARTITION `+f.oldName("events_low")+` CONCURRENTLY`)
	require.Error(t, err, "the detach waits out the reader's snapshot and is cancelled")
	_, err = conn.Exec(t.Context(), `RESET statement_timeout`)
	require.NoError(t, err)
	conn.Release()
	release()

	err = schemachange.DropOldTable(t.Context(), f.pool, s.lock, swapped, schemachange.Options{})
	assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, "DETACH PARTITION ... CONCURRENTLY pending")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "events_low")), "the detaching partition is not dropped")
}

// A table attached under the retained root while the drop waits for its
// lock is refused, even on a server whose default isolation is REPEATABLE
// READ or SERIALIZABLE. The drop's lock check runs before the lock wait;
// were the transaction to keep the snapshot that check took, the
// partition read after the lock would miss the attach, and the drop would
// take events_archive and its row with the retained tree. The drop runs at
// READ COMMITTED, so the read after the lock sees what the lock froze
// (ST-6).
func TestDropOldTableUnderAStricterDefaultIsolationRefusesATableAttachedWhileItWaitedForTheLock(t *testing.T) {
	for _, isolation := range []string{"repeatable read", "serializable"} {
		t.Run(isolation, func(t *testing.T) {
			f := newShadowFixture(t)
			s, swapped := f.swapEventsTree(t)
			f.exec(t, `
				CREATE TABLE %s.events_archive (
					id bigint PRIMARY KEY,
					note varchar(20) NOT NULL
				)`)
			f.exec(t, `INSERT INTO %s.events_archive VALUES (3500, 'kept')`)
			stricter := f.isolationPool(t, isolation)

			// The attach holds a lock on the retained root until it
			// commits, so the drop's ACCESS EXCLUSIVE waits behind it after
			// the drop's first statement ran.
			attacher, err := f.pool.Begin(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() {
				// Redundant safety closer: the attacher commits below, so
				// this returns the guaranteed ErrTxClosed.
				_ = attacher.Rollback(context.WithoutCancel(t.Context()))
			})
			_, err = attacher.Exec(t.Context(), `ALTER TABLE `+f.oldName("events")+` ATTACH PARTITION `+pgx.Identifier{f.schema, "events_archive"}.Sanitize()+` FOR VALUES FROM (3000) TO (4000)`)
			require.NoError(t, err)

			dropDone := make(chan error, 1)
			go func() {
				dropDone <- schemachange.DropOldTable(t.Context(), stricter, s.lock, swapped, schemachange.Options{LockTimeout: 14 * time.Second})
			}()
			const dropWaits = 10 * time.Second
			require.Eventually(t, func() bool { return f.backendWaitingOnLock(t, "LOCK TABLE %") }, dropWaits, 20*time.Millisecond)
			require.NoError(t, attacher.Commit(t.Context()))
			err = <-dropDone

			assert.Equal(t, schemachange.CausePartitionTreeDrift, schemachange.RefusalCauseOf(err))
			assert.ErrorContains(t, err, f.schema+".events_archive (relation")
			assert.True(t, f.relationExists(t, "events_archive"), "the attached table is not dropped")
			assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "events")), "the retained tree is not dropped")
		})
	}
}

// A retained partition detached since the swap is no longer under the
// root, so dropping the root does not drop it: the drop takes the rest of
// the retained tree and leaves events_low a table of its own with its
// 1000 rows, which is what an operator detaching it wanted.
func TestDropOldTableLeavesARetainedPartitionDetachedSinceTheSwap(t *testing.T) {
	f := newShadowFixture(t)
	s, swapped := f.swapEventsTree(t)
	f.exec(t, `ALTER TABLE `+f.oldName("events")+` DETACH PARTITION `+f.oldName("events_low"))

	require.NoError(t, schemachange.DropOldTable(t.Context(), f.pool, s.lock, swapped, schemachange.Options{}))
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "events")), "the retained root is dropped")
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "events_high_a")), "a retained partition still under it goes with it")
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+f.oldName("events_low")).Scan(&rows))
	assert.Equal(t, 1000, rows, "the detached partition keeps its rows")
}

// A partitioned table with no partitions swaps like any tree, and its
// swap records that it retained none, which the drop tells apart from a
// proof that records no partitions at all: the retained root is dropped.
func TestDropOldTableDropsTheRetainedRootOfATreeWithNoPartitions(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note varchar(20) NOT NULL
		) PARTITION BY RANGE (id)`)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")
	built := f.buildEventsTree(t, target, lock)
	require.Empty(t, built.Leaves())
	ready, err := schemachange.GateCutoverTree(t.Context(), f.pool, lock, built, nil, schemachange.Options{})
	require.NoError(t, err)
	swapped, err := schemachange.Cutover(t.Context(), f.pool, lock, ready, nil, schemachange.CutoverOptions{})
	require.NoError(t, err)

	require.NoError(t, schemachange.DropOldTable(t.Context(), f.pool, lock, swapped, schemachange.Options{}))
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "events")), "the retained root is dropped")
	assert.Equal(t, built.ShadowOID(), f.relationOID(t, "events"), "the shadow root is live")
}

// A tree's swap whose COMMIT the client never hears back from is settled by
// the catalog (LK-4), which cannot say which partitions the swap retained;
// the swap still knows them from the proof it gated, so its SwappedTable
// carries them and the drop takes the whole retained tree.
func TestDropOldTableDropsTheRetainedTreeOfASwapWhoseCommitWasLost(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	ready, err := f.gateTree(t, s, s.leaves)
	require.NoError(t, err)
	pc, err := pgxpool.ParseConfig(f.cfg.URL)
	require.NoError(t, err)
	var lose atomic.Bool
	dialer := &net.Dialer{}
	pc.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &unreachableConn{Conn: c, lose: &lose, eofOnCommit: true}, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	drain := func(context.Context, pgx.Tx) error {
		lose.Store(true)
		return nil
	}

	swapped, err := schemachange.Cutover(t.Context(), pool, s.lock, ready, drain, schemachange.CutoverOptions{})
	require.NoError(t, err, "the server committed, so the swap is reported as a success")
	require.NoError(t, schemachange.DropOldTable(t.Context(), f.pool, s.lock, swapped, schemachange.Options{}))
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "events")))
	assert.False(t, f.relationExists(t, schemachange.OldName(f.schema, "events_high_b")))
}

// A resume re-derives the swap's proof from the checkpoint's Proof, which
// records no partition tree, so it cannot say which partitions the swap
// retained; the drop refuses such a proof for a partitioned old table
// rather than drop whatever is under it.
func TestDropOldTableRefusesATreeProofWithoutItsRetainedPartitions(t *testing.T) {
	f := newShadowFixture(t)
	s, _ := f.swapEventsTree(t)
	inspected, err := schemachange.InspectSwapped(t.Context(), f.pool, s.lock, s.built.Proof(), schemachange.Options{})
	require.NoError(t, err)

	err = schemachange.DropOldTable(t.Context(), f.pool, s.lock, inspected, schemachange.Options{})
	assert.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "events")), "the retained tree is not dropped")
}

package checkpoint_test

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// reapDatabase is one database on a cluster that decodes WAL, with a store
// over it and the means to mint slots for tables of its own: every slot a
// test here creates belongs to one of these, so the reaper's judgement of
// "this database's slots" is observable.
type reapDatabase struct {
	cfg   dbconn.Config
	pool  *pgxpool.Pool
	store *checkpoint.Store
	// schema holds the tables slots are minted for.
	schema string
}

// newReapServer starts the cluster every database of the test shares.
func newReapServer(t *testing.T) string {
	t.Helper()
	return testutil.StartPostgresWithSettings(t, "wal_level=logical")
}

func newReapDatabase(t *testing.T, serverURL string) reapDatabase {
	t.Helper()
	return newReapDatabaseWaiting(t, serverURL, 0)
}

// newReapDatabaseWaiting is newReapDatabase with the pool's lock_timeout
// set, for a test that makes the reaper wait on a slot's lock.
func newReapDatabaseWaiting(t *testing.T, serverURL string, lockTimeout time.Duration) reapDatabase {
	t.Helper()
	cfg := dbconn.Config{URL: testutil.NewDatabase(t, serverURL), LockTimeout: lockTimeout}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	return reapDatabase{cfg: cfg, pool: pool, store: store, schema: testutil.NewSchema(t, pool)}
}

// slotFor creates a table of the given name, mints its copy-and-swap proof
// for a run that decodes WAL, and creates its slot, which is closed at once
// so nothing holds it; the slot is dropped after the test if the reaper did
// not get to it.
func (d reapDatabase) slotFor(t *testing.T, table string) (preflight.CopySwapTarget, *decode.Slot) {
	t.Helper()
	_, err := d.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s (
			id bigint PRIMARY KEY,
			note text
		)`, pgx.Identifier{d.schema, table}.Sanitize()))
	require.NoError(t, err)
	target, err := preflight.CheckCopySwap(t.Context(), d.pool, d.schema, table,
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	slot, err := decode.CreateSlot(t.Context(), d.cfg, d.pool, target)
	require.NoError(t, err)
	require.NoError(t, slot.Close(t.Context()))
	t.Cleanup(func() {
		assert.NoError(t, decode.DropSlot(context.WithoutCancel(t.Context()), d.cfg, d.pool, slot.Name()))
	})
	return target, slot
}

// claim saves a checkpoint row in phase that names the slot, under the
// table's lock session, the way a run claims its slot before creating it;
// the lock is let go once the row is down so a later claim can take it.
func (d reapDatabase) claim(t *testing.T, table, slotName string, phase checkpoint.Phase) checkpoint.Checkpoint {
	t.Helper()
	lock, err := dbconn.AcquireTableLock(t.Context(), d.cfg, d.schema, table)
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Release(t.Context())) }()
	cp := checkpoint.Checkpoint{
		Schema:            d.schema,
		Table:             table,
		ShadowTable:       "_pgsprite_" + table + "_new",
		SlotName:          slotName,
		PublicationName:   slotName,
		LastAppliedLSN:    decode.LSN(1),
		SourceFingerprint: "src-" + table,
		TargetFingerprint: "tgt-" + table,
		Phase:             phase,
	}
	require.NoError(t, d.store.Save(t.Context(), lock, cp))
	return cp
}

// slotExists asks the cluster, not the database: a slot the reaper must not
// touch is one in another database.
func slotExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_replication_slots WHERE slot_name = $1)`, name).Scan(&exists))
	return exists
}

// Two runs created slots; one wrote its row and is mid copy, the other
// left no row behind. The reaper drops only the orphan, publication and
// all, and names the live slot as kept. Once the live run's row turns
// terminal its slot is an orphan too and the next pass drops it (ST-3).
func TestReapOrphanSlotsDropsOrphansAndKeepsSlotsALiveRowNames(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, live := d.slotFor(t, "orders")
	_, orphan := d.slotFor(t, "ledger")
	d.claim(t, "orders", live.Name(), checkpoint.PhaseCopying)

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Dropped: []string{orphan.Name()}, Live: []string{live.Name()}}, reaped)
	assert.False(t, slotExists(t, d.pool, orphan.Name()))
	assert.True(t, slotExists(t, d.pool, live.Name()))
	var publications int
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_catalog.pg_publication WHERE pubname = $1`, orphan.Name()).Scan(&publications))
	assert.Zero(t, publications, "the orphan's publication goes with its slot")

	d.claim(t, "orders", live.Name(), checkpoint.PhaseDone)
	reaped, err = d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Dropped: []string{live.Name()}}, reaped)
	assert.False(t, slotExists(t, d.pool, live.Name()))

	reaped, err = d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{}, reaped, "a clean database has nothing to reap")
}

// A row a newer engine of the same format left in a phase this engine
// does not know may still be a live run decoding from its slot: terminal
// is done or failed by name, so the reaper reports the slot as live and
// leaves it rather than drop the newer engine's slot (ST-3).
func TestReapOrphanSlotsKeepsASlotARowInAnUnknownPhaseNames(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, live := d.slotFor(t, "orders")
	d.claim(t, "orders", live.Name(), checkpoint.PhaseCopying)
	_, err := d.pool.Exec(t.Context(), `
		UPDATE pgsprite.pgsprite_checkpoint
		SET phase = 'settling'
		WHERE slot_name = $1`, live.Name())
	require.NoError(t, err)

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Live: []string{live.Name()}}, reaped)
	assert.True(t, slotExists(t, d.pool, live.Name()))
}

// LiveRowNamesSlot reads every table's rows by slot name, the read the
// reaper decides ownership by: a slot a copying row of orders names is
// live whichever table asks, a name no row names is not, and once the row
// turns done the slot is no longer a live row's (ST-3).
func TestLiveRowNamesSlotReadsEveryTablesRows(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, slot := d.slotFor(t, "orders")
	_, unnamed := d.slotFor(t, "ledger")
	d.claim(t, "orders", slot.Name(), checkpoint.PhaseCopying)

	live, err := d.store.LiveRowNamesSlot(t.Context(), slot.Name())
	require.NoError(t, err)
	assert.True(t, live, "a copying row names the slot")
	live, err = d.store.LiveRowNamesSlot(t.Context(), unnamed.Name())
	require.NoError(t, err)
	assert.False(t, live, "no row names the ledger's slot")

	d.claim(t, "orders", slot.Name(), checkpoint.PhaseDone)
	live, err = d.store.LiveRowNamesSlot(t.Context(), slot.Name())
	require.NoError(t, err)
	assert.False(t, live, "a done row does not keep its slot")
}

// A slot a stream holds is somebody's right now, row or no row: the reaper
// reports it as active and leaves it, rather than wait out the holder and
// drop a slot it may be about to claim. A slot of another database on the
// same cluster is never read at all, so it is in no list and stays.
func TestReapOrphanSlotsLeavesHeldSlotsAndOtherDatabasesAlone(t *testing.T) {
	serverURL := newReapServer(t)
	d := newReapDatabase(t, serverURL)
	require.NoError(t, d.store.Ensure(t.Context()))
	target, held := d.slotFor(t, "orders")
	stream, err := decode.OpenStream(t.Context(), d.cfg, d.pool, target, held.ConsistentPoint())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stream.Close(context.WithoutCancel(t.Context()))) })
	const activeDeadline = 10 * time.Second
	const activePoll = 20 * time.Millisecond
	require.Eventually(t, func() bool {
		status, found, err := decode.InspectSlot(t.Context(), d.pool, held.Name())
		require.NoError(t, err)
		return found && status.Active
	}, activeDeadline, activePoll, "the stream's walsender should hold the slot")

	other := newReapDatabase(t, serverURL)
	_, elsewhere := other.slotFor(t, "orders")
	require.NotEqual(t, held.Name(), elsewhere.Name(), "the same table name in another database derives another slot")

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Active: []string{held.Name()}}, reaped)
	assert.True(t, slotExists(t, d.pool, held.Name()))
	assert.True(t, slotExists(t, d.pool, elsewhere.Name()), "another database's orphan is not this database's to drop")
}

// A slot that wears the engine's prefix without its shape is reported as
// foreign and left alone: the reaper drops only what the engine creates.
func TestReapOrphanSlotsReportsAPrefixWearingForeignSlot(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	const foreign = "pgsprite_backup"
	_, err := d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, foreign)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, foreign)
		assert.NoError(t, err)
	})

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Foreign: []string{foreign}}, reaped)
	assert.True(t, slotExists(t, d.pool, foreign))
}

// A slot of the engine's name shape that decodes with another output plugin
// was made by another tool, since every engine slot decodes with pgoutput:
// the pass reports it as foreign and leaves it, though no row names it.
func TestReapOrphanSlotsReportsAnEngineShapedSlotOfAnotherPluginAsForeign(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	const other = "pgsprite_0000beef"
	_, err := d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'test_decoding')`, other)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, other)
		assert.NoError(t, err)
	})

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{Foreign: []string{other}}, reaped)
	assert.True(t, slotExists(t, d.pool, other))
}

// An orphan of the engine's name shape whose same-named publication
// publishes every table loses its slot and keeps its publication: the drop
// takes the slot first, then refuses the publication as not the route's
// single-table one. The pass stops at that slot with that refusal, and its
// report lists the slot as dropped, since the server no longer has it, and
// names it in Failed as the slot the pass stopped at (ST-3).
func TestReapOrphanSlotsReportsASlotDroppedBeforeItsPublicationWasRefused(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	const name = "pgsprite_ffff0000"
	_, err := d.pool.Exec(t.Context(), `CREATE PUBLICATION pgsprite_ffff0000 FOR ALL TABLES`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS pgsprite_ffff0000`)
		assert.NoError(t, err)
	})
	_, err = d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `
			SELECT pg_drop_replication_slot(slot_name)
			FROM pg_catalog.pg_replication_slots
			WHERE slot_name = $1`, name)
		assert.NoError(t, err)
	})

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)

	require.ErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign, "the publication's refusal is in the chain")
	assert.Equal(t, decode.ForeignObjectPublication, foreign.Object)
	assert.Equal(t, checkpoint.Reaped{Dropped: []string{name}, Failed: name}, reaped)
	assert.False(t, slotExists(t, d.pool, name), "the slot was dropped")
	var publications int
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_catalog.pg_publication WHERE pubname = $1`, name).Scan(&publications))
	assert.Equal(t, 1, publications, "the FOR ALL TABLES publication is left")
}

// An orphan whose same-named publication has the route's settings but
// publishes no table is treated the same way: DROP TABLE leaves the
// route's publication so, but so does an operator emptying it by hand,
// and the reaper has no proof the table is gone to tell the two apart. It
// drops the slot and refuses the publication, which `pg-sprite discard`
// of the dropped table clears (ST-3).
func TestReapOrphanSlotsRefusesAPublicationThatPublishesNoTable(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	const name = "pgsprite_ffff0000"
	// Every operation and no table: the route's settings, emptied.
	_, err := d.pool.Exec(t.Context(), `CREATE PUBLICATION pgsprite_ffff0000`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS pgsprite_ffff0000`)
		assert.NoError(t, err)
	})
	_, err = d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `
			SELECT pg_drop_replication_slot(slot_name)
			FROM pg_catalog.pg_replication_slots
			WHERE slot_name = $1`, name)
		assert.NoError(t, err)
	})

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)

	require.ErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	var foreign *decode.ForeignStateError
	require.ErrorAs(t, err, &foreign, "the publication's refusal is in the chain")
	assert.Equal(t, decode.ForeignObjectPublication, foreign.Object)
	assert.Equal(t, checkpoint.Reaped{Dropped: []string{name}, Failed: name}, reaped)
	assert.False(t, slotExists(t, d.pool, name), "the slot was dropped")
	var publications int
	require.NoError(t, d.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_catalog.pg_publication WHERE pubname = $1`, name).Scan(&publications))
	assert.Equal(t, 1, publications, "the publication that publishes no table is left")
}

// A drop that fails before the slot is gone is the mirror case: the slot is
// still on the server and keeps WAL, so the pass stops at it without
// listing it as dropped. The drop's replication connection is refused here
// by the server itself, for a role without the REPLICATION attribute (ST-3).
func TestReapOrphanSlotsWhoseDropFailsBeforeTheSlotIsGoneListsNothingDropped(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	const name = "pgsprite_ffff0000"
	_, err := d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `
			SELECT pg_drop_replication_slot(slot_name)
			FROM pg_catalog.pg_replication_slots
			WHERE slot_name = $1`, name)
		assert.NoError(t, err)
	})
	role := testutil.NewRole(t, d.pool, "LOGIN NOREPLICATION PASSWORD 'reap-test-only'")
	u, err := url.Parse(d.cfg.URL)
	require.NoError(t, err)
	u.User = url.UserPassword(role, "reap-test-only")

	reaped, err := d.store.ReapOrphanSlots(t.Context(), dbconn.Config{URL: u.String()})

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "the server refuses a walsender to a role without REPLICATION")
	assert.NotErrorIs(t, err, decode.ErrSlotDroppedPublicationLeft)
	assert.Equal(t, checkpoint.Reaped{Failed: name}, reaped, "a slot still on the server is not reported dropped")
	assert.True(t, slotExists(t, d.pool, name))
}

// Without the checkpoint table no row can speak for any slot, so the pass
// is refused rather than read every slot as an orphan.
func TestReapOrphanSlotsRefusesWithoutTheCheckpointTable(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	_, orphan := d.slotFor(t, "orders")
	_, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.ErrorIs(t, err, checkpoint.ErrTableMissing)
	assert.True(t, slotExists(t, d.pool, orphan.Name()), "a refused pass drops nothing")
}

// The preview sorts one fixture of every kind — an orphan, a slot a live
// row names, a slot a stream holds, and a prefix-wearing foreign name — into
// the same lists the pass then reports, with the orphan the preview names
// as WouldDrop the one the pass drops. The preview itself drops nothing and
// takes no lock, so every slot is still there after it (ST-3).
func TestPreviewOrphanSlotsSortsAsTheReaperDoesAndDropsNothing(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	require.NoError(t, d.store.Ensure(t.Context()))
	_, orphan := d.slotFor(t, "ledger")
	_, live := d.slotFor(t, "orders")
	d.claim(t, "orders", live.Name(), checkpoint.PhaseCopying)
	heldTarget, held := d.slotFor(t, "events")
	stream, err := decode.OpenStream(t.Context(), d.cfg, d.pool, heldTarget, held.ConsistentPoint())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stream.Close(context.WithoutCancel(t.Context()))) })
	const activeDeadline = 10 * time.Second
	const activePoll = 20 * time.Millisecond
	require.Eventually(t, func() bool {
		status, found, err := decode.InspectSlot(t.Context(), d.pool, held.Name())
		require.NoError(t, err)
		return found && status.Active
	}, activeDeadline, activePoll, "the stream's walsender should hold the slot")
	const foreign = "pgsprite_backup"
	_, err = d.pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, foreign)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := d.pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, foreign)
		assert.NoError(t, err)
	})

	preview, err := d.store.PreviewOrphanSlots(t.Context())
	require.NoError(t, err)
	want := checkpoint.Reaped{
		WouldDrop: []string{orphan.Name()},
		Live:      []string{live.Name()},
		Active:    []string{held.Name()},
		Foreign:   []string{foreign},
	}
	assert.Equal(t, want, preview)
	for _, name := range []string{orphan.Name(), live.Name(), held.Name(), foreign} {
		assert.True(t, slotExists(t, d.pool, name), "the preview drops nothing: %s", name)
	}

	reaped, err := d.store.ReapOrphanSlots(t.Context(), d.cfg)
	require.NoError(t, err)
	assert.Equal(t, checkpoint.Reaped{
		Dropped: preview.WouldDrop,
		Live:    preview.Live,
		Active:  preview.Active,
		Foreign: preview.Foreign,
	}, reaped, "the pass drops what the preview would drop and keeps what it would keep")
	assert.False(t, slotExists(t, d.pool, orphan.Name()))
}

// The preview, like the pass, refuses a database without the checkpoint
// table rather than read every slot as an orphan.
func TestPreviewOrphanSlotsRefusesWithoutTheCheckpointTable(t *testing.T) {
	d := newReapDatabase(t, newReapServer(t))
	_, orphan := d.slotFor(t, "orders")
	_, err := d.store.PreviewOrphanSlots(t.Context())
	require.ErrorIs(t, err, checkpoint.ErrTableMissing)
	assert.True(t, slotExists(t, d.pool, orphan.Name()))
}

// reapOutcome is what a reaper pass run in the background came back with.
type reapOutcome struct {
	reaped checkpoint.Reaped
	err    error
}

// A run claims its slot under the engine's lock on the slot's name: it
// commits the row that names the slot and creates the slot before it lets
// go. A reaper that reaches the name meanwhile waits at the drop instead of
// dropping a slot the row is about to own, and once it gets its turn it
// reads the row and keeps the slot (ST-3).
func TestReapOrphanSlotsWaitsForARunClaimingTheSlot(t *testing.T) {
	const claimTimeout = 30 * time.Second
	d := newReapDatabaseWaiting(t, newReapServer(t), claimTimeout)
	require.NoError(t, d.store.Ensure(t.Context()))
	_, slot := d.slotFor(t, "orders")

	outcomes := make(chan reapOutcome, 1)
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	err := d.store.WithSlotLock(t.Context(), d.cfg, slot.Name(), func(ctx context.Context) error {
		wg.Go(func() {
			reaped, err := d.store.ReapOrphanSlots(ctx, d.cfg)
			outcomes <- reapOutcome{reaped: reaped, err: err}
		})
		// The callback asserts rather than requires: a failed step is
		// reported and the lock let go, so the reaper's outcome below is
		// still read instead of the test stopping inside the lock.
		const waitDeadline = 10 * time.Second
		const waitPoll = 20 * time.Millisecond
		assert.Eventually(t, func() bool { return waitingOnAnAdvisoryLock(t, d.pool) },
			waitDeadline, waitPoll, "the reaper should wait at the drop for the slot's lock")
		assert.True(t, slotExists(t, d.pool, slot.Name()), "nothing is dropped while the run holds the lock")
		d.claim(t, "orders", slot.Name(), checkpoint.PhaseCopying)
		return nil
	})
	require.NoError(t, err)

	select {
	case outcome := <-outcomes:
		require.NoError(t, outcome.err)
		assert.Equal(t, checkpoint.Reaped{Live: []string{slot.Name()}}, outcome.reaped)
	case <-time.After(claimTimeout):
		t.Fatal("the reaper did not finish once the lock was let go")
	}
	assert.True(t, slotExists(t, d.pool, slot.Name()), "the slot the row claimed is kept")
}

// waitingOnAnAdvisoryLock reports whether any backend of the pool's database
// is waiting for an advisory lock right now.
func waitingOnAnAdvisoryLock(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	var waiting bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_stat_activity
			WHERE datname = pg_catalog.current_database()
			  AND wait_event_type = 'Lock'
			  AND wait_event = 'advisory')`).Scan(&waiting))
	return waiting
}

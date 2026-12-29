package decode_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// newTreeSlotFixture is newSlotFixture for a partition tree: events,
// partitioned by RANGE (id) on its bigint primary key, with a leaf and a
// sub-partitioned partition whose two leaves sit a level down, and the
// target the tree check mints for its root.
func newTreeSlotFixture(t *testing.T) slotFixture {
	t.Helper()
	f := newSlotFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s.events_high_a PARTITION OF %[1]s.events_high FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `CREATE TABLE %[1]s.events_high_b PARTITION OF %[1]s.events_high FOR VALUES FROM (2000) TO (3000)`)
	return f.provenTree(t)
}

// provenTree is f with the target the tree check mints for its events root
// and the leaves a run reads for it.
func (f slotFixture) provenTree(t *testing.T) slotFixture {
	t.Helper()
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, "events",
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	f.target = target
	f.leaves, err = decode.ReadTreeLeaves(t.Context(), f.pool, target)
	require.NoError(t, err)
	return f
}

// The route's publication of a tree names the root alone and publishes its
// changes under each leaf, the shape it already admits for a plain table.
func TestCreateSlotPublishesATreeThroughItsRoot(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)

	var members []string
	rows, err := f.pool.Query(t.Context(), `
		SELECT n.nspname || '.' || c.relname
		FROM pg_publication_rel r
		JOIN pg_publication p ON p.oid = r.prpubid
		JOIN pg_class c ON c.oid = r.prrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE p.pubname = $1`, slot.Name())
	require.NoError(t, err)
	for rows.Next() {
		var m string
		require.NoError(t, rows.Scan(&m))
		members = append(members, m)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{f.schema + ".events"}, members, "the publication's one membership is the root")
	assert.Equal(t, []string{f.schema + ".events_high_a", f.schema + ".events_high_b", f.schema + ".events_low"},
		f.publishedTables(t, slot.Name()), "changes are published under each leaf, not the root")
}

// A tree's stream decodes every leaf and names, on each change, the leaf
// it was written to, two levels down included. An UPDATE that moves a row
// to another partition arrives as a Delete in its old leaf and an Insert
// in its new one, so each half can be judged against its own leaf's copy.
func TestStreamNamesTheLeafEachChangeOfATreeWasWrittenTo(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (5, 'low'), (1500, 'high a'), (2500, 'high b')`)
	f.exec(t, `UPDATE %s.events SET note = 'low, edited' WHERE id = 5`)
	f.exec(t, `UPDATE %s.events SET id = 2600 WHERE id = 1500`)
	f.exec(t, `DELETE FROM %s.events WHERE id = 2500`)

	type change struct {
		kind      decode.ChangeKind
		partition string
		key       int64
	}
	var got []change
	for _, ev := range nextChanges(t, stream, 7) {
		got = append(got, change{ev.Kind, ev.Partition, ev.Key})
	}
	assert.Equal(t, []change{
		{decode.Insert, "events_low", 5},
		{decode.Insert, "events_high_a", 1500},
		{decode.Insert, "events_high_b", 2500},
		{decode.Update, "events_low", 5},
		{decode.Delete, "events_high_a", 1500},
		{decode.Insert, "events_high_b", 2600},
		{decode.Delete, "events_high_b", 2500},
	}, got)
}

// A partition created under the tree after the stream opened joins the
// publication, but logical decoding carries no DDL, so the stream cannot
// tell which rows it holds against the copy: its first change stops the
// stream with ErrSourceTreeChanged, and the stream stays stopped.
func TestStreamStopsOnAChangeToAPartitionAddedAfterItOpened(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (5, 'low')`)
	ev := nextChange(t, stream)
	assert.Equal(t, "events_low", ev.Partition)

	f.exec(t, `CREATE TABLE %[1]s.events_later PARTITION OF %[1]s.events FOR VALUES FROM (3000) TO (4000)`)
	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (3500, 'later')`)

	err := nextError(t, stream)
	require.ErrorIs(t, err, decode.ErrSourceTreeChanged)
	assert.ErrorContains(t, err, fmt.Sprintf("%s.events_later", f.schema))
	_, err = stream.Next(t.Context(), streamWait)
	assert.ErrorIs(t, err, decode.ErrSourceTreeChanged, "a stopped stream stays stopped")
}

// openTreeStreamError opens a tree's stream with leaves and returns why it
// refused; a stream that opens instead is closed, so its hold on the slot
// does not outlast the test, and the test fails.
func (f slotFixture) openTreeStreamError(t *testing.T, leaves decode.TreeLeaves, from decode.LSN) error {
	t.Helper()
	stream, err := decode.OpenTreeStream(t.Context(), f.cfg, f.pool, leaves, from)
	if err == nil {
		assert.NoError(t, stream.Close(t.Context()))
		require.FailNow(t, "the tree's stream opened")
	}
	return err
}

// requireRunLeavesRefused opens the run's next stream with its leaves and
// requires it to refuse with ErrSourceTreeChanged, naming each of wants,
// and returns the refusal's message.
func (f slotFixture) requireRunLeavesRefused(t *testing.T, slot *decode.Slot, wants ...string) string {
	t.Helper()
	err := f.openTreeStreamError(t, f.leaves, slot.ConsistentPoint())
	require.ErrorIs(t, err, decode.ErrSourceTreeChanged)
	for _, want := range wants {
		assert.ErrorContains(t, err, want)
	}
	return err.Error()
}

// A run reads its leaves once, and every stream of the run opens with them.
// A partition that already holds rows, attached between the run's first
// stream and its next, would hold rows the copy never read, and logical
// decoding carries no DDL: the next stream refuses to open, naming the new
// leaf, rather than take it into the run.
func TestOpenTreeStreamRefusesALeafAttachedBetweenTwoStreamsOfARun(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	first := f.openStream(t, slot.ConsistentPoint())
	require.NoError(t, first.Close(t.Context()))

	f.exec(t, `
		CREATE TABLE %s.events_more (
			id bigint PRIMARY KEY,
			note text
		)`)
	f.exec(t, `INSERT INTO %s.events_more (id, note) VALUES (3500, 'held before the attach')`)
	f.exec(t, `ALTER TABLE %[1]s.events ATTACH PARTITION %[1]s.events_more FOR VALUES FROM (3000) TO (4000)`)

	f.requireRunLeavesRefused(t, slot, "events_more (OID", "is a leaf now")
}

// A leaf detached between two streams of a run is no longer published, so
// its later changes would never reach the shadow's copy of it: the next
// stream refuses to open, naming the leaf the run had.
func TestOpenTreeStreamRefusesALeafDetachedBetweenTwoStreamsOfARun(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)

	f.exec(t, `ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_low`)

	f.requireRunLeavesRefused(t, slot, "events_low (OID", "was a leaf of the run")
}

// A partition detached, written to, and attached again between two streams
// of a run keeps its OID and name, but its writes while detached never
// reached the slot, so the shadow's copy of it is stale. Its new
// pg_inherits row tells the next stream it is not the attachment the run
// read, and the stream refuses to open. That holds for a leaf and for a
// sub-partitioned partition, whose leaves' own attachments to it do not
// change but which leave the publication with it.
func TestOpenTreeStreamRefusesAPartitionDetachedAndAttachedAgainBetweenTwoStreamsOfARun(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)

	f.exec(t, `ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_low`)
	f.exec(t, `INSERT INTO %s.events_low (id, note) VALUES (7, 'written while detached')`)
	f.exec(t, `ALTER TABLE %[1]s.events ATTACH PARTITION %[1]s.events_low FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_high`)
	f.exec(t, `INSERT INTO %s.events_high (id, note) VALUES (1700, 'written while detached')`)
	f.exec(t, `ALTER TABLE %[1]s.events ATTACH PARTITION %[1]s.events_high FOR VALUES FROM (1000) TO (3000)`)

	refusal := f.requireRunLeavesRefused(t, slot, "events_low (OID", "events_high (OID", "was detached and attached again")
	assert.NotContains(t, refusal, "events_high_a", "the leaves' own attachments did not change")
}

// A partition attached from another schema holds rows the copy never read.
// The tree check refuses such a tree, so a leaf read that finds one refuses
// too, and the next stream of the run does not open on it.
func TestOpenTreeStreamRefusesAPartitionAttachedFromAnotherSchema(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	archive := testutil.NewSchema(t, f.pool)

	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.events_more (
			id bigint PRIMARY KEY,
			note text
		)`, archive))
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.events_more (id, note) VALUES (3500, 'held before the attach')`, archive))
	require.NoError(t, err)
	f.exec(t, fmt.Sprintf(`ALTER TABLE %%s.events ATTACH PARTITION %s.events_more FOR VALUES FROM (3000) TO (4000)`, archive))

	f.requireRunLeavesRefused(t, slot, fmt.Sprintf("%s.events_more (OID", archive), "is outside the root's schema")
}

// A TRUNCATE of one leaf names that leaf, not the root, whose other leaves
// keep their rows.
func TestStreamNamesTheLeafATruncateEmptied(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `TRUNCATE %s.events_low`)

	err := nextError(t, stream)
	require.ErrorIs(t, err, decode.ErrUnsupportedChange)
	assert.ErrorContains(t, err, fmt.Sprintf("TRUNCATE of %s.events_low at", f.schema))
}

// A root with no partitions yet is a tree whose run copies no rows. Its
// stream opens and decodes nothing until a partition is created under it,
// whose first change stops the stream as for any other tree change.
func TestTreeStreamOfARootWithNoPartitionsStopsOnTheFirstOneCreated(t *testing.T) {
	f := newSlotFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text
		) PARTITION BY RANGE (id)`)
	f = f.provenTree(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `CREATE TABLE %[1]s.events_first PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (5, 'first')`)

	err := nextError(t, stream)
	require.ErrorIs(t, err, decode.ErrSourceTreeChanged)
	assert.ErrorContains(t, err, fmt.Sprintf("%s.events_first", f.schema))
}

// A leaf renamed while a stream runs keeps its OID, so its next change
// arrives under a name the run's copy does not know it by: the stream stops
// with ErrSourceTreeChanged, as for any other change to the tree.
func TestStreamStopsOnALeafRenamedWhileItRuns(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (5, 'low')`)
	assert.Equal(t, "events_low", nextChange(t, stream).Partition)

	f.exec(t, `ALTER TABLE %s.events_low RENAME TO events_first`)
	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (6, 'low again')`)

	err := nextError(t, stream)
	require.ErrorIs(t, err, decode.ErrSourceTreeChanged)
	assert.ErrorContains(t, err, fmt.Sprintf("as %s.events_first", f.schema))
}

// A tree's root does not open through OpenStream, which would read no
// leaf, nor through OpenTreeStream with no leaves of a run.
func TestTreeStreamEntryPointsRefuseATreeWithoutTheRunsLeaves(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)

	_, err := decode.OpenStream(t.Context(), f.cfg, f.pool, f.target, slot.ConsistentPoint())
	require.ErrorIs(t, err, decode.ErrInvariantViolation)
	err = f.openTreeStreamError(t, decode.TreeLeaves{}, slot.ConsistentPoint())
	require.ErrorIs(t, err, decode.ErrInvariantViolation)
}

// A root dropped and recreated as a plain table under its name is no
// longer the partitioned table the target was proven for, so its leaves
// are not read: a stream would otherwise accept no relation at all.
func TestReadTreeLeavesRefusesARootThatIsNoLongerPartitioned(t *testing.T) {
	f := newTreeSlotFixture(t)

	f.exec(t, `DROP TABLE %s.events`)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text
		)`)
	_, err := decode.ReadTreeLeaves(t.Context(), f.pool, f.target)
	require.ErrorIs(t, err, decode.ErrInvariantViolation)
}

// A root renamed after it was proven keeps its OID, its kind, and its
// leaves, but is no longer the table the target names: its leaves are not
// read, so no stream of the run opens on it.
func TestOpenTreeStreamRefusesARootRenamedSinceItWasProven(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)

	f.exec(t, `ALTER TABLE %s.events RENAME TO events_renamed`)

	_, err := decode.ReadTreeLeaves(t.Context(), f.pool, f.target)
	require.ErrorIs(t, err, decode.ErrInvariantViolation)
	err = f.openTreeStreamError(t, f.leaves, slot.ConsistentPoint())
	require.ErrorIs(t, err, decode.ErrInvariantViolation)
}

// A plain table's changes carry no partition.
func TestStreamNamesNoPartitionForAPlainTable(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `INSERT INTO %s.ledger (id, note) VALUES (101, 'plain')`)
	assert.Empty(t, nextChange(t, stream).Partition)
}

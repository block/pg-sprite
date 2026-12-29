package decode_test

import (
	"context"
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
	target, err := preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, "events",
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	f.target = target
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

// The swap's drain opens a tree's stream while the swap holds ACCESS
// EXCLUSIVE on the root and every partition, so the stream reads the tree's
// leaves without locking any relation of it: here another session holds
// that lock on the root while the stream opens, and the stream still
// decodes the change written before the lock was taken.
func TestStreamOpensOnATreeWhoseRootIsLockedExclusively(t *testing.T) {
	f := newTreeSlotFixture(t)
	slot := f.createSlot(t)
	f.exec(t, `INSERT INTO %s.events (id, note) VALUES (2500, 'high b')`)
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) })
	_, err = tx.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.events IN ACCESS EXCLUSIVE MODE`, f.schema))
	require.NoError(t, err)

	stream := f.openStream(t, slot.ConsistentPoint())

	ev := nextChange(t, stream)
	assert.Equal(t, "events_high_b", ev.Partition)
	assert.EqualValues(t, 2500, ev.Key)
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

// A plain table's changes carry no partition.
func TestStreamNamesNoPartitionForAPlainTable(t *testing.T) {
	f := newSlotFixture(t)
	slot := f.createSlot(t)
	stream := f.openStream(t, slot.ConsistentPoint())

	f.exec(t, `INSERT INTO %s.ledger (id, note) VALUES (101, 'plain')`)
	assert.Empty(t, nextChange(t, stream).Partition)
}

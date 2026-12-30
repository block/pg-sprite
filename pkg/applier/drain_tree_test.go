package applier

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/decode"
)

// inLeaf marks a change as written to the named leaf of a partition tree.
func inLeaf(ev decode.ChangeEvent, leaf string) decode.ChangeEvent {
	ev.Partition = leaf
	return ev
}

// copied is the position of a leaf the copy has finished: every key landed.
func copied() copier.Position {
	return copier.Position{Cut: copier.NewWatermark(math.MaxInt64)}
}

// A hash-partitioned tree interleaves keys across leaves, so each change has
// to be judged against its own leaf's copy, not against one frontier: key 900
// in the copied leaf is flushed although the leaf being copied has not cut
// that high, and key 3 in the leaf not reached yet is discarded although the
// leaf being copied has landed it.
func TestDrainTreeJudgesEachChangeAgainstItsLeaf(t *testing.T) {
	b := NewBuffer()
	require.NoError(t, b.Add(inLeaf(update(10, 900, col("label", "copied leaf")), "events_p0")))
	require.NoError(t, b.Add(inLeaf(update(20, 4, col("label", "landed key")), "events_p1")))
	require.NoError(t, b.Add(inLeaf(update(30, 15, col("label", "in-flight key")), "events_p1")))
	require.NoError(t, b.Add(inLeaf(update(40, 25, col("label", "uncut key")), "events_p1")))
	require.NoError(t, b.Add(inLeaf(update(50, 3, col("label", "leaf not reached")), "events_p2")))

	batch, err := b.DrainTree(LeafPositions{
		"events_p0": copied(),
		"events_p1": position(t, 20, [2]int64{11, 20}),
		"events_p2": {},
	}, AllVisible())
	require.NoError(t, err)

	assert.Equal(t, []int64{4, 900}, keys(batch.Entries))
	assert.Equal(t, 2, batch.Discarded, "key 25 is above its leaf's cut and key 3 is in a leaf the copy has not reached")
	assert.Equal(t, 1, batch.Deferred, "key 15 waits for its leaf's chunk")
	assert.Equal(t, 1, b.Len())
	assert.Equal(t, "events_p1", entry(t, b, 15).Partition)
}

// A row an UPDATE moves to another leaf arrives as a delete in its old leaf
// and an insert in its new one, and each half is judged against its own
// leaf: the delete in the copied leaf flushes, and the insert in the leaf
// not reached yet is discarded, since that leaf's copy will read the row.
func TestDrainTreeJudgesARowMovedBetweenLeavesPerLeaf(t *testing.T) {
	b := NewBuffer()
	require.NoError(t, b.Add(inLeaf(del(10, 4), "events_p0")))
	require.NoError(t, b.Add(inLeaf(insert(10, 7, col("id", 7), col("label", "moved")), "events_p1")))

	batch, err := b.DrainTree(LeafPositions{"events_p0": copied(), "events_p1": {}}, AllVisible())
	require.NoError(t, err)

	require.Len(t, batch.Entries, 1)
	assert.Equal(t, Entry{Key: 4, Kind: DeleteMarker, Partition: "events_p0", FirstLSN: 10}, batch.Entries[0])
	assert.Equal(t, 1, batch.Discarded)
	assert.Equal(t, 0, b.Len())
}

// A change in a leaf the positions do not cover cannot be judged: DrainTree
// fails closed before it decides anything, so the buffer keeps every entry,
// including the one in the leaf it does know.
func TestDrainTreeRefusesALeafWithoutAPosition(t *testing.T) {
	b := NewBuffer()
	require.NoError(t, b.Add(inLeaf(update(10, 1, col("label", "a")), "events_p0")))
	require.NoError(t, b.Add(inLeaf(update(20, 2, col("label", "b")), "events_p9")))

	_, err := b.DrainTree(LeafPositions{"events_p0": copied()}, AllVisible())

	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Equal(t, 2, b.Len())
}

// A key belongs to one leaf while the tree is unchanged, so a change to a
// buffered key from another leaf — or a key move from an old key, or onto a
// new key, buffered in another leaf — is refused and leaves the buffer as it was: DrainTree would
// otherwise judge the entry against the wrong leaf's copy.
func TestBufferRefusesAKeyChangingLeaves(t *testing.T) {
	b := NewBuffer()
	require.NoError(t, b.Add(inLeaf(update(10, 1, col("label", "a")), "events_p0")))

	require.ErrorIs(t, b.Add(inLeaf(update(20, 1, col("label", "b")), "events_p1")), ErrInvariantViolation)
	require.ErrorIs(t, b.Add(inLeaf(keyMove(20, 1, 2, col("label", "b")), "events_p1")), ErrInvariantViolation)
	require.NoError(t, b.Add(inLeaf(del(30, 3), "events_p0")))
	require.ErrorIs(t, b.Add(inLeaf(keyMove(40, 5, 3, col("label", "c")), "events_p1")), ErrInvariantViolation,
		"a move onto a key buffered deleted in another leaf, which a move within one leaf may land on")

	assert.Equal(t, map[int64]Entry{
		1: {Key: 1, Kind: Image, Partition: "events_p0", Columns: []decode.Column{col("label", "a")}, FirstLSN: 10},
		3: {Key: 3, Kind: DeleteMarker, Partition: "events_p0", FirstLSN: 30},
	}, snapshot(b))
}

// An entry the buffer takes back keeps its leaf, so the next DrainTree
// judges it against the same leaf's copy: a batch Requeue puts back after a
// deferred flush, and an image Hold puts back with its completion pending.
func TestRebufferedEntriesKeepTheirLeaf(t *testing.T) {
	b := NewBuffer()
	require.NoError(t, b.Add(inLeaf(update(10, 4, col("label", "requeued")), "events_p0")))
	require.NoError(t, b.Add(inLeaf(keyMove(20, 7, 8, col("label", "held"), marker("blob")), "events_p1")))
	leaves := LeafPositions{"events_p0": copied(), "events_p1": copied()}
	batch, err := b.DrainTree(leaves, AllVisible())
	require.NoError(t, err)
	require.Len(t, batch.CompleteFirst(), 1)
	moved := batch.CompleteFirst()[0]

	require.NoError(t, b.Requeue(Batch{Entries: []Entry{entryOf(t, batch, 4), entryOf(t, batch, 7)}}))
	require.NoError(t, b.Hold([]HeldImage{{Entry: moved, Completed: []decode.Column{col("blob", "read")}, ReadLSN: 500}}))
	require.Equal(t, 1, b.Release(500))

	assert.Equal(t, "events_p0", entry(t, b, 4).Partition, "requeued")
	assert.Equal(t, "events_p1", entry(t, b, 7).Partition, "requeued old key")
	assert.Equal(t, "events_p1", entry(t, b, 8).Partition, "held and released")
}

// entryOf is the entry under key in batch.
func entryOf(t *testing.T, batch Batch, key int64) Entry {
	t.Helper()
	for _, e := range batch.Entries {
		if e.Key == key {
			return e
		}
	}
	require.FailNow(t, "no entry in the batch", "key %d", key)
	return Entry{}
}

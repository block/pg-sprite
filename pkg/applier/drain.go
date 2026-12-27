package applier

import (
	"sort"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/decode"
)

// Batch is what one Drain decided: the entries to flush now, in ascending key
// order, and how many buffered entries it discarded or left waiting. The
// flush takes two passes over Entries: it completes every entry CompleteFirst
// names, then writes the rest. Key order does not express that dependency.
type Batch struct {
	// Entries are the landed keys' entries, each a copy the buffer no longer
	// holds; a later Add for the same key does not change it. They are in
	// ascending key order, which is not an order the flush may write them
	// in one pass: a moved image sorts by its new key, after or before the
	// delete marker at the old key it still has to read (see CompleteFirst).
	Entries []Entry
	// Discarded counts the entries dropped because their keys were uncut:
	// the copier's own read of those chunks will see the change.
	Discarded int
	// Deferred counts the entries still buffered because their keys are
	// inside an in-flight chunk, or are moved images whose old key's entry
	// is in flight or invisible, or travel with an invisible image. This is
	// the number a stalled catch-up is waiting on the copier for.
	Deferred int
	// Held counts the entries still buffered because a flush held them (see
	// Buffer.Hold) — with a completion, or because their shadow row was
	// absent: they wait for the stream to pass the position of the flush's
	// read, not for the copier.
	Held int
	// Invisible counts the entries still buffered because the snapshot the
	// drain judged them against did not show their transaction visible yet
	// (see Snapshot). They wait for a later drain's snapshot, not for the
	// copier; an entry deferred only because it travels with one of them
	// counts as Deferred.
	Invisible int
}

// OldestFirstLSN returns the earliest FirstLSN among the batch's entries, and
// false when the batch is empty. Until the flush of this batch commits, the
// position the stream owner may confirm is bounded by this and by the
// buffer's OldestPending together, whichever is lower: the batch's entries
// have left the buffer, so OldestPending alone no longer covers them, and a
// restart after a failed flush must replay from a position their first
// event's transaction committed above.
func (b Batch) OldestFirstLSN() (decode.LSN, bool) {
	var oldest decode.LSN
	found := false
	for _, e := range b.Entries {
		if !found || e.FirstLSN < oldest {
			oldest = e.FirstLSN
			found = true
		}
	}
	return oldest, found
}

// CompleteFirst returns the images whose value depends on a row the flush
// must read before it writes anything in the batch: the moved images still
// carrying an unchanged-TOAST marker. For an image whose OldKey was not
// reused, the value lives in the shadow row under OldKey (D13), and the delete
// marker at that old key may be in the batch too, sorted by its own key, so a
// flush that wrote Entries in order could delete the row before reading it.
// For an image whose OldKeyReused is set, the old key's shadow row is another
// row's and the value is read from the source row under Key; it is named all
// the same, since it has to be whole before it is written. An image that did
// not move is not named: its marker stands for the row under its own key,
// which no other entry deletes — the primary path's upsert writes only
// present columns and leaves that value in place, and the fallback, which
// needs every image whole, completes it from that row before the fallback's
// own deletes. The result is in Entries' order and copies them: a completion
// the flush reads comes back to the buffer through Buffer.Hold, not through
// the batch.
func (b Batch) CompleteFirst() []Entry {
	var first []Entry
	for _, e := range b.Entries {
		if e.Kind == Image && e.OldKey != nil && e.HasMarker() {
			e.Columns = cloneColumns(e.Columns)
			first = append(first, e)
		}
	}
	return first
}

// Drain decides every buffered entry against one reading of the copier's
// position and one snapshot of the source. Each key is judged on its own
// (CO-4): an uncut key's entry is discarded, because the copier's own read
// of that chunk will see the change; a landed key's entry is flushed; an
// in-flight key's entry stays buffered until a later Drain finds its chunk
// landed. Discarding is sound only when the copier reads an uncut key's
// chunk after the buffered change is visible, so the caller adds every
// event it holds, then takes snap, then reads the copier's Position, then
// drains: a transaction snap shows visible is visible to every read the
// copier or a flush makes after it. An entry whose transaction snap does
// not show visible yet stays buffered whatever its key's state — discarded,
// the copier's read could miss it; flushed, a completion read could — and
// is judged again by the next Drain. Discarded and flushed entries leave the
// buffer; a flush that then fails is not re-buffered — the stream replays
// from its last confirmed position, which stays below OldestPending and the
// batch's OldestFirstLSN until the flush commits, and rebuilds them.
//
// An image that moved from an old key, and the entry still buffered at that
// old key, travel together once neither is uncut: the image waits while the
// old key's entry is in flight or invisible, and the old key's entry waits
// while the image is invisible. The flush completes the image's
// unchanged-TOAST markers before it deletes anything (D13), and that reading
// must not race the copy of the old key's row or a transaction no snapshot
// shows yet; Batch.CompleteFirst names the images it applies to. A landed
// old key's entry does not wait for an image whose own chunk is in flight:
// the row's unique values are still under the old key in the shadow, and
// the chunk's insert of the row under the new key collides with them until
// that entry flushes, so holding it back would wait on a chunk that is
// waiting on it. The image, flushed once its chunk lands, finds the old
// key's shadow row gone and completes from the source row under its own key
// instead, held until the stream passes the read (D13). An image whose
// completion is pending (Buffer.Hold) stays buffered whatever its key's
// state, until Release lets the completion in or an event drops it.
//
// Drain is for a plain table's buffer, whose entries name no partition. A
// partition tree's leaves are copied one at a time, each to its own
// position, so its buffer drains through DrainTree; one position would
// judge every leaf's entries against whichever leaf it was read from.
func (b *Buffer) Drain(pos copier.Position, snap Snapshot) Batch {
	return b.drain(func(e *Entry) copier.KeyState { return pos.Classify(e.Key) }, snap)
}

// drain is Drain with each entry's key state read by classify: from one
// table's position, or from the position of the leaf the entry was written
// to (DrainTree).
func (b *Buffer) drain(classify func(*Entry) copier.KeyState, snap Snapshot) Batch {
	// INV: CO-4
	state := make(map[int64]copier.KeyState, len(b.entries))
	invisible := make(map[int64]struct{})
	for key, e := range b.entries {
		state[key] = classify(e)
		if !snap.Visible(e.Xid) {
			// An invisible entry waits as an in-flight one does, and so
			// does anything that travels with it.
			state[key] = copier.KeyInFlight
			invisible[key] = struct{}{}
		}
	}
	b.deferPairs(state, invisible)
	var batch Batch
	b.hasOldest = false
	for key, e := range b.entries {
		if _, pending := b.pending[key]; pending {
			batch.Held++
			b.trackOldest(e.FirstLSN)
			continue
		}
		if _, waits := invisible[key]; waits {
			batch.Invisible++
			b.trackOldest(e.FirstLSN)
			continue
		}
		switch state[key] {
		case copier.KeyUncut:
			b.remove(key)
			batch.Discarded++
		case copier.KeyLanded:
			b.remove(key)
			batch.Entries = append(batch.Entries, *e)
		case copier.KeyInFlight:
			batch.Deferred++
			b.trackOldest(e.FirstLSN)
		}
	}
	// Key order makes the batch deterministic for callers and tests. It is not
	// a write order: a moved image's completion read of the old key's row must
	// precede the delete marker at that key, and the two sort independently.
	// CompleteFirst carries that dependency.
	sort.Slice(batch.Entries, func(i, j int) bool { return batch.Entries[i].Key < batch.Entries[j].Key })
	return batch
}

// movePair is an image that moved from an old key whose entry is also
// buffered: the two halves of a move that Drain judges together.
type movePair struct {
	image, old int64
}

// deferPairs marks both halves of every travelling pair in flight when the
// pair must wait together (see waitsTogether). Two images may share one old
// key, so a deferral can spread through that key to another pair; the passes
// repeat until one changes nothing. Every pass that continues moves at least
// one key to in flight, so the work is bounded by the number of pairs
// squared, not by the buffer: the pairs are collected once, and a buffer
// with no moves costs one scan. invisible names the keys whose entries are
// in flight for their transaction's visibility rather than for a chunk.
func (b *Buffer) deferPairs(state map[int64]copier.KeyState, invisible map[int64]struct{}) {
	var pairs []movePair
	for key, e := range b.entries {
		if e.OldKey == nil {
			continue
		}
		if _, paired := b.entries[*e.OldKey]; paired {
			pairs = append(pairs, movePair{image: key, old: *e.OldKey})
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range pairs {
			_, imageInvisible := invisible[p.image]
			if !waitsTogether(state[p.image], state[p.old], imageInvisible) {
				continue
			}
			if state[p.image] != copier.KeyInFlight || state[p.old] != copier.KeyInFlight {
				state[p.image] = copier.KeyInFlight
				state[p.old] = copier.KeyInFlight
				changed = true
			}
		}
	}
}

// waitsTogether reports whether a moved image and its old key's entry must
// both be deferred: neither is uncut, and the old key's entry is in flight —
// for its chunk or for its visibility — or the image is invisible. An image
// in flight for its chunk alone does not hold a landed old key's entry back
// (see Drain): the chunk cannot land while that entry's row still holds the
// moved row's unique values in the shadow.
func waitsTogether(image, old copier.KeyState, imageInvisible bool) bool {
	if image == copier.KeyUncut || old == copier.KeyUncut {
		return false
	}
	return old == copier.KeyInFlight || imageInvisible
}

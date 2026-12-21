package applier

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/internal/chunksql"
)

// ErrInvariantViolation aliases dbconn's fail-closed error class so one
// errors.Is check covers a breach raised here or in the connection layer.
var ErrInvariantViolation = dbconn.ErrInvariantViolation

// ErrTableLockLost aliases dbconn's table lock loss: every LK-1 error the
// applier returns for a lost lock wraps it, with ErrInvariantViolation.
var ErrTableLockLost = dbconn.ErrTableLockLost

// ErrConversionDrift aliases the one sentinel every guarded transaction
// wraps when the catalog the conversion expressions resolve in has changed
// since the shadow build (CO-9); the flusher's drift wraps it together with
// ErrInvariantViolation, so a caller can tell this breach from any other.
var ErrConversionDrift = chunksql.ErrConversionDrift

// Buffer holds the latest knowledge of every primary key captured since the
// last flush: one Entry per key, merged rather than replaced, so a flush
// applies each key once with its newest image or deletion (CO-5). It is not
// safe for concurrent use; the stream owner adds and drains it from one
// goroutine.
type Buffer struct {
	entries map[int64]*Entry
	// movedFrom indexes the images that left each key: the keys of every
	// buffered Image whose OldKey is the map key. It is kept exact by put
	// and remove so an event that lands a row on a key finds the images
	// that left it without a scan.
	movedFrom map[int64]map[int64]struct{}
	// pending holds, by key, the completion a held image is waiting to take
	// (see Hold and Release). A key's entry and its pending completion are
	// written together by Hold and dropped together by any later write to
	// the key.
	pending map[int64]pendingCompletion
	// oldest is the least FirstLSN among entries, kept as entries are
	// written and recomputed by Drain, so OldestPending is read without a
	// scan however often the stream owner asks; hasOldest is false when the
	// buffer is empty.
	oldest    decode.LSN
	hasOldest bool
}

// NewBuffer returns an empty buffer.
func NewBuffer() *Buffer {
	return &Buffer{
		entries:   make(map[int64]*Entry),
		movedFrom: make(map[int64]map[int64]struct{}),
		pending:   make(map[int64]pendingCompletion),
	}
}

// Len reports how many keys are buffered, including entries a Drain deferred
// or held.
func (b *Buffer) Len() int { return len(b.entries) }

// OldestPending returns the earliest FirstLSN among buffered entries: the
// delivered position the earliest buffered event arrived with. A stream
// confirmed past it could have discarded that event's transaction, so the
// confirmed position must stay at or below it — and, until the flush of a
// drained Batch commits, at or below that batch's OldestFirstLSN too. It
// never falls below what the stream had confirmed when the event arrived,
// so a stream always accepts it. The second result is false when the buffer
// is empty.
func (b *Buffer) OldestPending() (decode.LSN, bool) {
	return b.oldest, b.hasOldest
}

// Add merges one decoded change into the buffer in stream order. An event the
// source could not have produced given what is already buffered — an UPDATE
// or INSERT over a deleted row, an INSERT over a live one, an INSERT missing a
// value, a move onto a live key or from a deleted one, a change to a key in a
// partition other than the one its buffered entry was written to — returns
// ErrInvariantViolation, and the buffer is left as it was.
func (b *Buffer) Add(ev decode.ChangeEvent) error {
	// INV: CO-5, CO-8
	if err := b.checkPartition(ev); err != nil {
		return err
	}
	switch ev.Kind {
	case decode.Insert:
		return b.addInsert(ev)
	case decode.Update:
		if ev.OldKey != nil && *ev.OldKey != ev.Key {
			return b.addKeyMove(ev)
		}
		return b.addUpdate(ev)
	case decode.Delete:
		b.addDelete(ev)
		return nil
	default:
		return fmt.Errorf("%w (CO-5): buffer key %d: unknown change kind %s", ErrInvariantViolation, ev.Key, ev.Kind)
	}
}

// checkPartition refuses an event whose key, or whose moving row's old key,
// is buffered from another partition. A phase-1 tree is partitioned by its
// primary key, so the server routes a key to one leaf while the tree is
// unchanged: a row that changes leaves changes key, and arrives as a delete
// and an insert under different keys. The same key in two leaves means the
// tree's bounds moved under the stream, and DrainTree would judge the entry
// against the wrong leaf's copy.
func (b *Buffer) checkPartition(ev decode.ChangeEvent) error {
	if cur := b.entries[ev.Key]; cur != nil && cur.Partition != ev.Partition {
		return fmt.Errorf("%w (CO-5): buffer key %d: change in partition %q over an entry buffered from partition %q",
			ErrInvariantViolation, ev.Key, ev.Partition, cur.Partition)
	}
	if ev.OldKey == nil {
		return nil
	}
	if from := b.entries[*ev.OldKey]; from != nil && from.Partition != ev.Partition {
		return fmt.Errorf("%w (CO-5): buffer key %d: key move in partition %q from %d, which is buffered from partition %q",
			ErrInvariantViolation, ev.Key, ev.Partition, *ev.OldKey, from.Partition)
	}
	return nil
}

// addInsert creates a complete image; an INSERT carries every column's value
// (CO-8) and can only follow a deletion or nothing at all. The inserted row
// is a different row from any that left this key, so those images can no
// longer complete from the key's shadow row.
func (b *Buffer) addInsert(ev decode.ChangeEvent) error {
	cur := b.entries[ev.Key]
	if cur != nil && cur.Kind == Image {
		return fmt.Errorf("%w (CO-5): buffer key %d: insert over a buffered image", ErrInvariantViolation, ev.Key)
	}
	for _, c := range ev.Columns {
		if !c.Present() {
			return fmt.Errorf("%w (CO-8): buffer key %d: insert omits column %s", ErrInvariantViolation, ev.Key, c.Name())
		}
	}
	b.markOldKeyReused(ev.Key, nil)
	b.put(&Entry{Key: ev.Key, Kind: Image, Partition: ev.Partition, Columns: cloneColumns(ev.Columns), FirstLSN: firstLSN(ev.Delivered, cur), Xid: ev.Xid})
	return nil
}

// addUpdate overlays the event's present columns onto the buffered image for
// the key, so a column the event omitted keeps the value an earlier event
// supplied — or stays a marker when none did (CO-8). An UPDATE of a key the
// buffer holds deleted cannot have happened on the source. An UPDATE of a key
// the buffer does not hold shows a live row there, which is a different row
// from any that left the key.
func (b *Buffer) addUpdate(ev decode.ChangeEvent) error {
	cur, ok := b.entries[ev.Key]
	if !ok {
		b.markOldKeyReused(ev.Key, nil)
		b.put(&Entry{Key: ev.Key, Kind: Image, Partition: ev.Partition, Columns: cloneColumns(ev.Columns), FirstLSN: ev.Delivered, Xid: ev.Xid})
		return nil
	}
	if cur.Kind == DeleteMarker {
		return fmt.Errorf("%w (CO-5): buffer key %d: update over a buffered delete", ErrInvariantViolation, ev.Key)
	}
	cur.overlay(ev.Columns)
	cur.Xid = ev.Xid
	return nil
}

// addKeyMove enters an UPDATE that moved the primary key as two entries: a
// delete marker at the old key and an image at the new key that remembers the
// key the row's pre-buffer version lives under (CO-5). The new image starts
// from the old key's buffered image when there is one, so a column the move's
// event omitted keeps a value an earlier event at the old key supplied, and
// overlays the move's present columns. When that buffered image had itself
// moved, the new image inherits its OldKey: the row's shadow row, which the
// flush completes a surviving marker from (D13), is under the key the row
// started at, not the key it passed through, whose shadow row is absent or
// another row's; it inherits OldKeyReused with it. The moving row is a
// different row from any other that left the new key, so those images can no
// longer complete from its shadow row — but a row returning to its own origin
// is not a reuse of it. The source cannot move a row from a key it has
// deleted or onto a key that is still live.
func (b *Buffer) addKeyMove(ev decode.ChangeEvent) error {
	oldKey := *ev.OldKey
	cur := b.entries[ev.Key]
	if cur != nil && cur.Kind == Image {
		return fmt.Errorf("%w (CO-5): buffer key %d: key move from %d onto a buffered image", ErrInvariantViolation, ev.Key, oldKey)
	}
	from := b.entries[oldKey]
	if from != nil && from.Kind == DeleteMarker {
		return fmt.Errorf("%w (CO-5): buffer key %d: key move from %d, which is buffered deleted", ErrInvariantViolation, ev.Key, oldKey)
	}
	b.markOldKeyReused(ev.Key, from)
	moved := &Entry{Key: ev.Key, Kind: Image, Partition: ev.Partition, OldKey: &oldKey, FirstLSN: firstLSN(ev.Delivered, cur, from), Xid: ev.Xid}
	if from != nil {
		moved.Columns = cloneColumns(from.Columns)
		moved.overlay(ev.Columns)
		if from.OldKey != nil {
			origin := *from.OldKey
			moved.OldKey = &origin
			moved.OldKeyReused = from.OldKeyReused
		}
	} else {
		moved.Columns = cloneColumns(ev.Columns)
	}
	b.put(moved)
	b.put(&Entry{Key: oldKey, Kind: DeleteMarker, Partition: ev.Partition, FirstLSN: firstLSN(ev.Delivered, from), Xid: ev.Xid})
	return nil
}

// addDelete replaces whatever the key held with a delete marker: the newest
// fact about the key is that its row is gone (CO-5).
func (b *Buffer) addDelete(ev decode.ChangeEvent) {
	b.put(&Entry{Key: ev.Key, Kind: DeleteMarker, Partition: ev.Partition, FirstLSN: firstLSN(ev.Delivered, b.entries[ev.Key]), Xid: ev.Xid})
}

// markOldKeyReused records that key now holds a row other than the one each
// buffered image that left it carried, so those images' markers cannot be
// completed from key's shadow row (D13), and a completion one of them is
// holding may have read that other row. mover is the entry of the row now
// landing on key, when the landing is a move: a row returning to the key it
// started at is not a reuse of it.
func (b *Buffer) markOldKeyReused(key int64, mover *Entry) {
	for imageKey := range b.movedFrom[key] {
		if e := b.entries[imageKey]; e != mover {
			e.OldKeyReused = true
			b.dropPending(imageKey)
		}
	}
}

// put stores the entry under its key, keeps movedFrom exact, drops any
// completion pending under the key — the write is an event the completion
// read may have seen — and keeps the oldest pending position current. An
// entry only ever replaces one with an equal or later FirstLSN, so the
// minimum never rises on a write.
func (b *Buffer) put(e *Entry) {
	b.unindex(b.entries[e.Key])
	b.dropPending(e.Key)
	b.entries[e.Key] = e
	if e.OldKey != nil {
		images := b.movedFrom[*e.OldKey]
		if images == nil {
			images = make(map[int64]struct{})
			b.movedFrom[*e.OldKey] = images
		}
		images[e.Key] = struct{}{}
	}
	b.trackOldest(e.FirstLSN)
}

// remove drops the entry under key, with any completion pending for it, and
// keeps movedFrom exact.
func (b *Buffer) remove(key int64) {
	b.unindex(b.entries[key])
	b.dropPending(key)
	delete(b.entries, key)
}

// unindex takes a replaced or removed entry out of movedFrom; nil and an
// entry without an OldKey are not indexed.
func (b *Buffer) unindex(e *Entry) {
	if e == nil || e.OldKey == nil {
		return
	}
	images := b.movedFrom[*e.OldKey]
	delete(images, e.Key)
	if len(images) == 0 {
		delete(b.movedFrom, *e.OldKey)
	}
}

// trackOldest lowers the oldest pending position to lsn when lsn is below it
// or nothing is tracked yet.
func (b *Buffer) trackOldest(lsn decode.LSN) {
	if !b.hasOldest || lsn < b.oldest {
		b.oldest = lsn
		b.hasOldest = true
	}
}

// firstLSN is the earliest position a new entry still owes the stream: the
// delivered position this event arrived with, or an earlier one carried by
// any entry it replaces or continues.
func firstLSN(lsn decode.LSN, replaced ...*Entry) decode.LSN {
	for _, e := range replaced {
		if e != nil && e.FirstLSN < lsn {
			lsn = e.FirstLSN
		}
	}
	return lsn
}

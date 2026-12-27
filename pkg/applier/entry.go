package applier

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/decode"
)

// EntryKind is what a buffered entry asks the flush to do for its key.
type EntryKind uint8

const (
	// Image writes the row: an upsert of every present column, with any
	// non-present column completed by the flush (CO-8).
	Image EntryKind = iota + 1
	// DeleteMarker removes the row.
	DeleteMarker
)

// String returns the stable kind name.
func (k EntryKind) String() string {
	switch k {
	case Image:
		return "image"
	case DeleteMarker:
		return "delete-marker"
	default:
		return fmt.Sprintf("EntryKind(%d)", k)
	}
}

// Entry is the buffer's latest knowledge of one primary key: at most one per
// key at any flush (CO-5).
type Entry struct {
	Key  int64
	Kind EntryKind
	// Partition is, for a partition tree's buffer, the leaf partition the
	// key's changes were written to (decode.ChangeEvent.Partition); it is
	// empty for a plain table. Every partition key of a phase-1 tree is its
	// primary key, so a key belongs to one leaf for as long as the tree is
	// unchanged, and DrainTree judges the entry against that leaf's copy.
	Partition string
	// OldKey is set on an Image whose row moved since the last flush. It is
	// the key the row started at — the only key whose shadow row can hold
	// the row's pre-buffer version — however many moves the buffer merged,
	// and it equals Key when the row moved away and back. The entry at that
	// key, if still buffered, is flushed in the same batch as this image or
	// deferred with it, never before it, because the flush completes this
	// image's unchanged-TOAST markers before it deletes anything (D13).
	OldKey *int64
	// OldKeyReused is set on an Image with an OldKey when the source has
	// since put another row at that key, so the shadow row the copier reads
	// or has read there is that row's, not this one's pre-buffer version.
	// The flush completes a reused image's markers from the source row under
	// Key, never from the old key's shadow row (D13). Inherited through a
	// chain of moves with OldKey; a row returning to its own origin is not a
	// reuse.
	OldKeyReused bool
	// AbsenceAwaited is set on a marker-bearing Image of a row that did not
	// move once a flush has found the shadow holding no row under Key and held
	// the image until the stream passed that check (D13). The source can have
	// deleted the row before the chunk covering its key was read, with the
	// DELETE still undelivered, so a first absence is waited out; an image
	// that returns with the flag set and the row still absent is one the
	// stream holds live, which is an invariant violation (CO-8). A new entry
	// for the key never carries it.
	AbsenceAwaited bool
	// Columns is the merged row image for an Image, in the decoded column
	// order; an absent column is an unchanged-TOAST marker whose
	// value no buffered event carried. It is nil for a DeleteMarker.
	Columns []decode.Column
	// FirstLSN is the delivered position the earliest event this entry still
	// holds arrived with (decode.ChangeEvent.Delivered): a stream confirmed
	// past it could have discarded that event's transaction, so the entry
	// would be lost on replay. It is not the event's own LSN, which can lie
	// below a position already confirmed.
	FirstLSN decode.LSN
	// Xid is the transaction of the latest event merged into this entry
	// (decode.ChangeEvent.Xid). Drain judges the entry only once a snapshot
	// of the source shows that transaction visible: a commit the stream
	// has delivered can still be invisible to readers while the server
	// waits on WAL flush or synchronous replication, and a copier read or
	// flush read taken in that window would not see it. The latest
	// transaction suffices because transactions that write the same key
	// are serialized by the row's lock, which is released only after the
	// earlier one became visible.
	Xid uint32
}

// HasMarker reports whether the image still carries a column no buffered
// event supplied, so the flush must complete it (CO-8).
func (e Entry) HasMarker() bool {
	for _, c := range e.Columns {
		if !c.Present() {
			return true
		}
	}
	return false
}

// overlay assigns every present column of cols onto the image by name,
// appending a name the image does not hold yet, and leaves the rest alone.
func (e *Entry) overlay(cols []decode.Column) {
	for _, c := range cols {
		if !c.Present() {
			continue
		}
		if i := e.index(c.Name()); i >= 0 {
			e.Columns[i] = c
			continue
		}
		e.Columns = append(e.Columns, c)
	}
}

// fill assigns every present column of cols that the image still carries as
// a marker, or does not hold yet, and leaves a column the image already has
// a value for alone: a value an event supplied after the completion was read
// is newer than the completion.
func (e *Entry) fill(cols []decode.Column) {
	for _, c := range cols {
		if !c.Present() {
			continue
		}
		i := e.index(c.Name())
		if i >= 0 && e.Columns[i].Present() {
			continue
		}
		if i >= 0 {
			e.Columns[i] = c
			continue
		}
		e.Columns = append(e.Columns, c)
	}
}

func (e Entry) index(name string) int {
	for i, c := range e.Columns {
		if c.Name() == name {
			return i
		}
	}
	return -1
}

func cloneColumns(cols []decode.Column) []decode.Column {
	if cols == nil {
		return nil
	}
	out := make([]decode.Column, len(cols))
	copy(out, cols)
	return out
}

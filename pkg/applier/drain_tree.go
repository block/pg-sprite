package applier

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/copier"
)

// LeafPositions is one reading of a partition tree's copy: the copier
// Position of every leaf of the tree, by leaf name in the tree's schema
// (decode.ChangeEvent.Partition). A leaf the copy has not reached has the
// zero Position, so every key in it is uncut; a leaf it has finished has a
// complete cut and nothing in flight, so every key in it is landed; the leaf
// being copied is judged by key, as a plain table is. Every leaf's Position
// is read together, after the drain's snapshot, as Drain requires of one
// table's.
type LeafPositions map[string]copier.Position

// DrainTree is Drain for a partition tree's buffer: each entry is judged
// against the position of the leaf its changes were written to (P4). A change
// in a leaf already copied is flushed, one in a leaf not reached yet is
// discarded, since that leaf's copy will read it, and one in the leaf being
// copied is judged by key. A row that moved between leaves is a delete in its
// old leaf and an insert in its new one, under different keys, and each is
// judged against its own leaf; a key move within a leaf is judged as Drain
// judges one. The flush writes through the shadow's root, which routes each
// image to its leaf.
//
// An entry naming no leaf, or a leaf positions does not hold, returns
// ErrInvariantViolation and leaves the buffer as it was: the stream decodes
// only the proven tree's leaves, and the positions cover every one of them,
// so either is a caller that wired the wrong buffer or positions.
func (b *Buffer) DrainTree(positions LeafPositions, snap Snapshot) (Batch, error) {
	// INV: CO-4
	for key, e := range b.entries {
		if _, ok := positions[e.Partition]; !ok {
			return Batch{}, fmt.Errorf("%w (CO-4): buffer key %d: change in partition %q, which the tree's copy has no position for",
				ErrInvariantViolation, key, e.Partition)
		}
	}
	return b.drain(func(e *Entry) copier.KeyState { return positions[e.Partition].Classify(e.Key) }, snap), nil
}

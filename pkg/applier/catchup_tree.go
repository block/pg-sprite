package applier

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/decode"
)

// TreePositionSource reports where a partition tree's copy stands in every
// leaf, so a drain can judge each change against its own leaf's copy (P4).
// It names every leaf of the proven tree, including the leaves the copy has
// not reached, whose Position is the zero value, and the leaves it has
// finished, whose Position stays valid after their copier returns.
type TreePositionSource interface {
	LeafPositions() LeafPositions
}

// NewTreeCatchup is NewCatchup for a partition tree: it reads the tree's
// stream, which names the leaf each change was written to, judges every
// change against the position leaves reports for that leaf, and flushes
// through flusher, whose shadow is the tree's shadow root, so the server
// routes each image to its shadow leaf. It refuses a flusher for a plain
// table, whose keys one position judges (NewCatchup).
func NewTreeCatchup(stream *decode.Stream, flusher *Flusher, leaves TreePositionSource, opts CatchupOptions) (*Catchup, error) {
	if err := requireStreamAndFlusher(stream, flusher); err != nil {
		return nil, err
	}
	if leaves == nil {
		return nil, fmt.Errorf("%w (CO-4): catch-up requires the copier's position in every leaf", ErrInvariantViolation)
	}
	if !flusher.target.Tree() {
		return nil, fmt.Errorf("%w (CO-4): catch-up on %s.%s judges leaves, but the table is not a partition tree", ErrInvariantViolation, flusher.target.Schema(), flusher.target.Table())
	}
	c, err := newCatchup(stream, flusher, opts)
	if err != nil {
		return nil, err
	}
	c.leaves = leaves
	return c, nil
}

// treeLanded reports a tree's copy with every key of every leaf landed and
// nothing in flight. A reading that names no leaf proves nothing landed, so
// a deferred batch is judged again rather than failed as one the source
// would refuse.
func treeLanded(leaves LeafPositions) bool {
	if len(leaves) == 0 {
		return false
	}
	for _, pos := range leaves {
		if !copyLanded(pos) {
			return false
		}
	}
	return true
}

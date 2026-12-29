package schemachange

import (
	"fmt"
	"math"
	"sync"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
)

// leafPositions is where a live tree run's copy stands in every leaf, for
// the tree catch-up to judge each change against its own leaf (CO-4). A
// leaf's position starts at the frontier the row records for it, read as
// landed through that frontier and uncut above it; while a leaf is copied
// its copier's own position stands in for it, and once its copy has
// returned complete it reads as landed throughout. The catch-up reads it
// from its own goroutine while the copy moves from leaf to leaf.
type leafPositions struct {
	mu        sync.Mutex
	names     []string
	positions []copier.Position
	copying   int
	copier    *copier.Copier
}

// newLeafPositions starts every leaf at the frontier progress records for
// it; progress lists the leaves in order (checkLeafProgress).
func newLeafPositions(progress []checkpoint.PartitionProgress) *leafPositions {
	p := &leafPositions{copying: -1}
	for _, leaf := range progress {
		p.names = append(p.names, leaf.Partition)
		p.positions = append(p.positions, copier.Position{Watermark: leaf.Watermark, Cut: leaf.Watermark})
	}
	return p
}

// LeafPositions implements applier.TreePositionSource.
func (p *leafPositions) LeafPositions() applier.LeafPositions {
	p.mu.Lock()
	defer p.mu.Unlock()
	leaves := make(applier.LeafPositions, len(p.names))
	for i, name := range p.names {
		leaves[name] = p.positions[i]
		if i == p.copying {
			leaves[name] = p.copier.Position()
		}
	}
	return leaves
}

// start makes leaf i's copier the source of its position. A quiesced run
// has no catch-up reading positions, and a nil leafPositions does nothing.
func (p *leafPositions) start(i int, c *copier.Copier) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.copying, p.copier = i, c
}

// finish records leaf i as the copier left it: landed throughout when its
// copy completed, else as far as it landed, and stops reading the copier.
func (p *leafPositions) finish(i int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	landed := p.copier.Position().Watermark
	p.positions[i] = copier.Position{Watermark: landed, Cut: landed}
	p.copying, p.copier = -1, nil
}

// newLiveTreeFill is the fill of a live tree run: the leaves' positions,
// read from the row's partition progress. A row past the copy must record
// every leaf complete, since the catch-up then writes into every leaf.
func newLiveTreeFill(state *runState, lag *streamLag) (liveFill, error) {
	if err := checkLeafProgress(state.cp, state.built.Leaves()); err != nil {
		return liveFill{}, err
	}
	if state.cp.Phase != checkpoint.PhaseCopying {
		if _, err := landedThrough(state.cp); err != nil {
			return liveFill{}, err
		}
	}
	return liveFill{leaves: newLeafPositions(state.cp.PartitionProgress), lag: lag}, nil
}

// landedThrough is the watermark the swap's drain judges the gathered
// changes against: the row's for a plain table; for a tree, whose row
// keeps its frontiers per leaf, the complete watermark, once every leaf's
// copy is complete, which the drain needs, since the drain runs only past
// the copy. A tree row with a leaf short of complete is refused (CO-4).
func landedThrough(cp checkpoint.Checkpoint) (copier.Watermark, error) {
	if len(cp.PartitionProgress) == 0 {
		return cp.Watermark, nil
	}
	for _, leaf := range cp.PartitionProgress {
		if !leaf.Watermark.Complete() {
			// INV: CO-4
			return copier.Watermark{}, fmt.Errorf("%w (CO-4): checkpoint row for %s.%s is in phase %s with partition %s copied short of its key space", ErrInvariantViolation, cp.Schema, cp.Table, cp.Phase, leaf.Partition)
		}
	}
	// Every leaf's copy landed the whole of its key space: the frontier
	// past every key.
	return copier.NewWatermark(math.MaxInt64), nil
}

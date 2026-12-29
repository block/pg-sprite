package schemachange

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
)

// The swap's drain judges what it gathered against one watermark. A plain
// table's row carries it; a tree's row keeps none, its frontiers being per
// leaf, so the drain takes the complete watermark once every leaf is
// copied, and a tree row with a leaf short of complete is refused rather
// than read as nothing landed, which would discard every drained change.
func TestLandedThroughReadsATreeRowsFrontiersPerLeaf(t *testing.T) {
	complete := copier.NewWatermark(math.MaxInt64)
	plain := checkpoint.Checkpoint{Schema: "app", Table: "orders", Watermark: copier.NewWatermark(4000)}
	got, err := landedThrough(plain)
	require.NoError(t, err)
	assert.Equal(t, copier.NewWatermark(4000), got, "a plain table's row carries its own watermark")

	tree := checkpoint.Checkpoint{Schema: "app", Table: "events", Phase: checkpoint.PhaseCutover, PartitionProgress: []checkpoint.PartitionProgress{
		{Partition: "events_low", Watermark: complete},
		{Partition: "events_high_a", Watermark: complete},
	}}
	got, err = landedThrough(tree)
	require.NoError(t, err)
	assert.True(t, got.Complete(), "every leaf copied reads as landed throughout")

	tree.PartitionProgress[1].Watermark = copier.NewWatermark(1500)
	_, err = landedThrough(tree)
	assert.ErrorIs(t, err, ErrInvariantViolation)
	assert.ErrorContains(t, err, "events_high_a")
}

// A live tree run's catch-up starts with every leaf where the row left
// it: landed through the leaf's frontier and uncut above it, so a change
// above the frontier is left for the copy, and a leaf not yet begun reads
// as nothing landed.
func TestLeafPositionsStartEachLeafAtItsRecordedFrontier(t *testing.T) {
	complete := copier.NewWatermark(math.MaxInt64)
	p := newLeafPositions([]checkpoint.PartitionProgress{
		{Partition: "events_low", Watermark: complete},
		{Partition: "events_high_a", Watermark: copier.NewWatermark(1499)},
		{Partition: "events_high_b"},
	})

	assert.Equal(t, applier.LeafPositions{
		"events_low":    {Watermark: complete, Cut: complete},
		"events_high_a": {Watermark: copier.NewWatermark(1499), Cut: copier.NewWatermark(1499)},
		"events_high_b": {},
	}, p.LeafPositions())
}

// A quiesced tree run has no catch-up and passes no positions; starting
// and finishing a leaf's copy on them does nothing.
func TestNilLeafPositionsIgnoreTheCopy(t *testing.T) {
	var p *leafPositions
	assert.NotPanics(t, func() {
		p.start(0, nil)
		p.finish(0)
	})
}

// A tree's live passes share one carry budget, since the swap compares
// every leaf's carried keys under one lock: each pass may leave what the
// passes before it left over, and none once it is spent. A zero allowance
// tells the pass to leave no key, so a spent budget never reads as the
// default.
func TestCarryAllowanceSharesTheBudgetAcrossLeaves(t *testing.T) {
	assert.Equal(t, checksum.MaxCarryKeys, carryAllowance(0, 0), "no configured count is the maximum")
	assert.Equal(t, checksum.MaxCarryKeys-24, carryAllowance(0, 24))
	assert.Equal(t, 6, carryAllowance(10, 4), "what the earlier leaves left of a configured count")
	assert.Equal(t, 0, carryAllowance(10, 10), "a spent budget leaves no key")
	assert.Equal(t, 0, carryAllowance(10, 12), "never below zero")
}

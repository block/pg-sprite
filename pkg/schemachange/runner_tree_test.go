package schemachange

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// A tree run reads each leaf's frontier from the row's entry at the leaf's
// position, so a row whose progress does not list the shadow tree's leaves
// one for one, in order, is an invariant violation rather than an index
// past the end or another leaf's frontier.
func TestCheckLeafProgressRefusesProgressThatDoesNotListTheLeavesInOrder(t *testing.T) {
	leaves := []LeafShadow{{source: "events_low"}, {source: "events_high_a"}}
	row := func(names ...string) checkpoint.Checkpoint {
		cp := checkpoint.Checkpoint{Schema: "app", Table: "events"}
		for _, name := range names {
			cp.PartitionProgress = append(cp.PartitionProgress, checkpoint.PartitionProgress{Partition: name})
		}
		return cp
	}

	assert.NoError(t, checkLeafProgress(row("events_low", "events_high_a"), leaves))
	assert.ErrorIs(t, checkLeafProgress(row("events_low"), leaves), ErrInvariantViolation, "one leaf's progress is missing")
	assert.ErrorIs(t, checkLeafProgress(row(), leaves), ErrInvariantViolation, "a plain table's row")
	assert.ErrorIs(t, checkLeafProgress(row("events_high_a", "events_low"), leaves), ErrInvariantViolation, "the leaves in another order")
}

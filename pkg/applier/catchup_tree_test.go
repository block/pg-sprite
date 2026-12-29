package applier

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/decode"
)

// leavesStub reports a fixed reading of every leaf's copy.
type leavesStub LeafPositions

func (l leavesStub) LeafPositions() LeafPositions { return LeafPositions(l) }

// A tree's catch-up without its stream, its flusher, or its leaves'
// positions is a programming error reported as an invariant violation, and
// so is a flusher for a plain table, whose keys one position judges.
func TestNewTreeCatchupRefusesMissingPartsAndAPlainTable(t *testing.T) {
	leaves := leavesStub{"events_low": copied()}

	_, err := NewTreeCatchup(nil, &Flusher{}, leaves, CatchupOptions{})
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "ST-4")

	_, err = NewTreeCatchup(&decode.Stream{}, nil, leaves, CatchupOptions{})
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "ST-6")

	_, err = NewTreeCatchup(&decode.Stream{}, &Flusher{}, nil, CatchupOptions{})
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "every leaf")

	_, err = NewTreeCatchup(&decode.Stream{}, &Flusher{}, leaves, CatchupOptions{})
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "not a partition tree")
}

// A tree's copy has landed only when every leaf has: one leaf still being
// copied, or not reached, keeps it unlanded, and a reading that names no
// leaf proves nothing.
func TestTreeLandedRequiresEveryLeafLanded(t *testing.T) {
	assert.True(t, treeLanded(LeafPositions{"events_low": copied(), "events_high": copied()}))
	assert.False(t, treeLanded(LeafPositions{"events_low": copied(), "events_high": position(t, 20, [2]int64{11, 20})}),
		"a leaf with a chunk in flight")
	assert.False(t, treeLanded(LeafPositions{"events_low": copied(), "events_high": {}}), "a leaf the copy has not reached")
	assert.False(t, treeLanded(LeafPositions{}), "no leaf")
}

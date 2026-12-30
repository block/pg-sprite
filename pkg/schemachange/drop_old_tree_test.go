package schemachange

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The drift the old tree's drop refuses on names each partition under the
// root the swap did not retain and each retained one with a detach
// pending; a retained partition no longer under the root is not dropped,
// so it is no drift, and a retained tree at rest has none.
func TestOldTreeDriftNamesEveryPartitionTheSwapDidNotLeaveThere(t *testing.T) {
	retained := []uint32{11, 12, 13}

	assert.Empty(t, oldTreeDrift(retained, []oldPartition{{oid: 11, name: "s.a"}, {oid: 12, name: "s.b"}, {oid: 13, name: "s.c"}}))
	assert.Equal(t, []string{
		"s.b has a DETACH PARTITION ... CONCURRENTLY pending",
		"s.archive (relation 99) attached",
	}, oldTreeDrift(retained, []oldPartition{
		{oid: 11, name: "s.a"},
		{oid: 12, name: "s.b", detachPending: true},
		{oid: 99, name: "s.archive"},
	}))
}

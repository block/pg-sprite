package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Only a partitioned table that is not itself a partition has its
// partitions read: a sub-partitioned partition named as the target is
// refused as a partition, and its subtree is read when the change names the
// root.
func TestOnlyATreeRootHasItsPartitionsRead(t *testing.T) {
	f := supportedCopySwapShape()
	assert.False(t, f.isTreeRoot(), "a plain table")

	f.relkind = "p"
	assert.True(t, f.isTreeRoot(), "a partitioned table that is no partition")

	f.isPartition = true
	assert.False(t, f.isTreeRoot(), "a sub-partitioned partition")
}

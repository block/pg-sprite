package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The key and index steps' errors name a node by noun: a table an ATTACH
// PARTITION will attach is not a partition yet, so it is a table, and a
// partition of the tree is a partition.
func TestPartitionNodeNoun(t *testing.T) {
	assert.Equal(t, "table", standaloneTable(100, "app", "events_2027").noun())
	assert.Equal(t, "partition", partitionNode{oid: 101, schema: "app", name: "events_2026", relkind: "r"}.noun())
}

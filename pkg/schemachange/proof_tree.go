package schemachange

import (
	"strings"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// proof is the tree's partition pairs as a Proof records them; nil for the
// zero tree, a plain table's.
func (t shadowTree) proof() []PartitionProof {
	var partitions []PartitionProof
	for _, p := range t.partitions {
		partitions = append(partitions, PartitionProof{
			Source: p.source, Shadow: p.shadow, Parent: p.parent,
			Bound: p.bound, PartitionKey: p.partitionKey,
			SourceOID: p.sourceOID, ShadowOID: p.shadowOID,
		})
	}
	return partitions
}

// recordedTree is the source tree a row's proof records, as a shadowTree
// whose partitions are the proof's; only what treeDrift reads is set.
func recordedTree(row Proof) shadowTree {
	tree := shadowTree{schema: row.Schema, root: row.SourceTable, rootOID: row.SourceOID}
	for _, p := range row.Partitions {
		tree.partitions = append(tree.partitions, shadowTreePartition{
			source: p.Source, shadow: p.Shadow, parent: p.Parent,
			bound: p.Bound, partitionKey: p.PartitionKey,
			sourceOID: p.SourceOID, shadowOID: p.ShadowOID,
		})
	}
	return tree
}

// derivedPartitions is the source tree an inspection re-derived, as the
// catalog read treeDrift compares a recorded tree with.
func derivedPartitions(derived Proof) []treePartition {
	now := make([]treePartition, 0, len(derived.Partitions))
	for _, p := range derived.Partitions {
		now = append(now, treePartition{
			oid: p.SourceOID, name: p.Source, parent: p.Parent,
			bound: p.Bound, partitionKey: p.PartitionKey, namespace: derived.Schema,
		})
	}
	return now
}

// checkRecordedTree refuses, partition-tree-drift, a resume whose source
// tree is not the one the row's proof records: a partition dropped and
// created again under its name and bound while the run was stopped pairs
// with its shadow partition by name, so only its OID shows that it holds
// rows the stopped copy never read. The refusal names what the run leaves
// standing, for a restart or a discard.
func checkRecordedTree(cp checkpoint.Checkpoint, row, derived Proof) error {
	drift := treeDrift(recordedTree(row), derivedPartitions(derived))
	if len(drift) == 0 {
		return nil
	}
	// INV: ST-6
	return refuse(CausePartitionTreeDrift, []error{standingRun(cp)}, "the partition tree rooted at %s.%s changed while its run was stopped: %s; "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree",
		row.Schema, row.SourceTable, strings.Join(drift, "; "))
}

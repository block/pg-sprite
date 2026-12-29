package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// checkTreeDrift reads, in tx, the partitions under the source tree's root
// and refuses, CausePartitionTreeDrift, when they are not the partitions
// the shadow tree pairs (P5). Partition maintenance is DDL, which logical
// decoding does not carry: a partition attached or created during the run
// brings rows no copy reads and no change announces, one detached or
// dropped takes rows out of the source silently, and one moved to another
// bound or parent changes which rows it holds. Partitions are matched by
// OID, so a partition detached and attached again under another bound is a
// change of that partition, and one dropped and created again under the
// same name is one gone and one added. The detail lists every partition
// added, gone, or changed, so the operator sees what maintenance ran.
//
// The check is a read of the catalog under tx's snapshot, for a tree's run
// to make at each checkpoint write, so a resume never continues over a
// changed tree, and again under the cutover lock, where no partition
// maintenance can run beside it.
func checkTreeDrift(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	// INV: ST-6
	now, err := listTreePartitions(ctx, tx, tree.schema, tree.rootOID)
	if err != nil {
		return err
	}
	drift := treeDrift(tree, now)
	if len(drift) == 0 {
		return nil
	}
	return refuse(CausePartitionTreeDrift, nil, "the partition tree rooted at %s.%s changed since its shadow tree was built: %s; "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree",
		tree.schema, tree.root, strings.Join(drift, "; "))
}

// treeDrift lists every partition of now, the tree as read, that tree does
// not record — added — or records differently, and every partition tree
// records that now lacks — gone — matching the two by source OID.
func treeDrift(tree shadowTree, now []treePartition) []string {
	unseen := make(map[uint32]shadowTreePartition, len(tree.partitions))
	for _, p := range tree.partitions {
		unseen[p.sourceOID] = p
	}
	var drift []string
	for _, p := range now {
		was, paired := unseen[p.oid]
		if !paired {
			drift = append(drift, fmt.Sprintf("%s.%s added under %s as %s", p.namespace, p.name, p.parent, p.bound))
			continue
		}
		delete(unseen, p.oid)
		if change := partitionChange(tree.schema, was, p); change != "" {
			drift = append(drift, change)
		}
	}
	for _, was := range tree.partitions {
		if _, gone := unseen[was.sourceOID]; gone {
			drift = append(drift, fmt.Sprintf("%s.%s gone", tree.schema, was.source))
		}
	}
	return drift
}

// partitionChange describes how a partition the shadow tree pairs now
// differs from what the tree recorded — its name, schema, parent, bound,
// or partition key — or returns "" when it does not.
func partitionChange(schema string, was shadowTreePartition, now treePartition) string {
	var changes []string
	if now.name != was.source {
		changes = append(changes, "renamed to "+now.name)
	}
	if now.namespace != schema {
		changes = append(changes, "moved to schema "+now.namespace)
	}
	if now.parent != was.parent {
		changes = append(changes, fmt.Sprintf("now under %s, was under %s", now.parent, was.parent))
	}
	if now.bound != was.bound {
		changes = append(changes, fmt.Sprintf("now %s, was %s", now.bound, was.bound))
	}
	if now.partitionKey != was.partitionKey {
		changes = append(changes, fmt.Sprintf("now partitioned by %q, was by %q", now.partitionKey, was.partitionKey))
	}
	if len(changes) == 0 {
		return ""
	}
	return fmt.Sprintf("%s.%s %s", schema, was.source, strings.Join(changes, ", "))
}

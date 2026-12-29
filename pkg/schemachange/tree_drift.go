package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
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
// same name is one gone and one added. A partition detached and attached
// again under the same bound is a change too: the stream carried none of
// the writes made to it while it was out of the tree, which its new
// pg_inherits row shows. The detail lists every partition added, gone, or
// changed, so the operator sees what maintenance ran.
//
// The check is a read of the catalog under tx's snapshot, for a tree's
// cutover to make under its lock, where no partition maintenance can run
// beside it (readTreeAsBuilt).
func checkTreeDrift(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	// INV: ST-6
	now, err := readTreeAsBuilt(ctx, tx, tree.schema, tree.rootOID)
	if err != nil {
		return err
	}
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
	if len(drift) == 0 {
		return nil
	}
	return refuse(CausePartitionTreeDrift, nil, "the partition tree rooted at %s.%s changed since its shadow tree was built: %s; "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree",
		tree.schema, tree.root, strings.Join(drift, "; "))
}

// readTreeAsBuilt lists the partitions under rootOID with the catalog alone
// on the search_path, as the build recorded them, so a function outside
// the catalog in a key prints schema-qualified in both. It reads in a
// savepoint it rolls back, which undoes its SET LOCAL and leaves the
// caller's search_path as it was.
func readTreeAsBuilt(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) ([]treePartition, error) {
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("open the partition tree drift check's savepoint: %w", err)
	}
	partitions, err := listUnderCatalogPath(ctx, savepoint, schema, rootOID)
	if rollbackErr := savepoint.Rollback(ctx); rollbackErr != nil {
		return nil, fmt.Errorf("roll back the partition tree drift check's savepoint: %w", rollbackErr)
	}
	return partitions, err
}

// listUnderCatalogPath sets the catalog alone as tx's search_path and
// lists the partitions under rootOID.
func listUnderCatalogPath(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) ([]treePartition, error) {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return nil, fmt.Errorf("set partition tree drift search_path: %w", err)
	}
	return listTreePartitions(ctx, tx, schema, rootOID)
}

// partitionChange describes how a partition the shadow tree pairs now
// differs from what the tree recorded — its name, schema, parent, bound,
// or partition key, or else its attachment — or returns "" when it does
// not.
func partitionChange(schema string, was shadowTreePartition, now treePartition) string {
	changes := recordedChanges(schema, was, now)
	if len(changes) == 0 && now.attachment != was.attachment {
		changes = append(changes, "detached and attached again under the same bound, or detaching")
	}
	if len(changes) == 0 {
		return ""
	}
	return fmt.Sprintf("%s.%s %s", schema, was.source, strings.Join(changes, ", "))
}

// recordedChanges lists each fact the shadow tree recorded for a partition
// — its name, schema, parent, bound, and partition key — that now differs.
func recordedChanges(schema string, was shadowTreePartition, now treePartition) []string {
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
	return changes
}

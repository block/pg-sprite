package schemachange

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/preflight"
)

// retainedPartitions is the OID of every partition of built's source tree,
// at every depth, in the order its proof lists them: what the swap left
// under the old root, and what dropping the old root drops with it. It is
// nil for a plain table, and empty, not nil, for a tree with no partitions,
// so the drop can tell that tree from a proof that records none.
func retainedPartitions(built BuiltShadow) []uint32 {
	if !built.target.Tree() {
		return nil
	}
	oids := make([]uint32, 0, len(built.tree.partitions))
	for _, p := range built.tree.partitions {
		oids = append(oids, p.sourceOID)
	}
	return oids
}

// oldPartition is one partition under the retained root, read from
// pg_inherits at every depth.
type oldPartition struct {
	oid           uint32
	name          string
	detachPending bool
}

// confirmOldTree refuses, under the lock on the retained root, an old
// relation holding a partition the drop must not take. DROP TABLE of a
// partitioned root drops every partition under it, so a table attached
// under the old root since the swap would be dropped with rows nothing
// copied, and a partition whose DETACH PARTITION ... CONCURRENTLY began
// since the swap is one an operator was keeping as a table of its own
// (partition-tree-drift). A retained partition no longer under the root,
// detached or dropped since the swap, is not dropped, so it does not
// refuse. A partitioned old relation the proof records
// no partitions for is a tree's proof InspectSwapped re-derived, which
// cannot say what the swap retained, and is refused as a proof mismatch;
// a plain table the proof records partitions for is the same mismatch the
// other way. The partitions are read from pg_inherits, not
// pg_partition_tree, so a detach-pending one is listed too.
func confirmOldTree(ctx context.Context, tx pgx.Tx, swapped SwappedTable) error {
	schema, old := swapped.Schema(), swapped.OldTable()
	relkind, err := relationKind(ctx, tx, swapped.OldOID())
	if err != nil {
		return err
	}
	partitioned := relkind == "p"
	if partitioned != (swapped.oldPartitions != nil) {
		return fmt.Errorf("%w: old table %s.%s has relkind %q, and the swapped table proof records %d partitions for it",
			preflight.ErrCopySwapProofMismatch, schema, old, relkind, len(swapped.oldPartitions))
	}
	if !partitioned {
		return nil
	}
	now, err := readOldPartitions(ctx, tx, swapped.OldOID())
	if err != nil {
		return err
	}
	if drift := oldTreeDrift(swapped.oldPartitions, now); len(drift) > 0 {
		// INV: ST-6
		return refuse(CausePartitionTreeDrift, nil, "the retained tree %s.%s holds partitions the swap did not leave there, so dropping it would drop more than the swap retained: %s; "+
			"detach each table attached since the swap, and finish each pending detach with DETACH PARTITION ... FINALIZE, then drop the retained tree again", schema, old, strings.Join(drift, "; "))
	}
	return nil
}

// oldTreeDrift describes each partition under the retained root that the
// swap did not retain or whose detach is pending.
func oldTreeDrift(retained []uint32, now []oldPartition) []string {
	var drift []string
	for _, p := range now {
		if change := partitionUnderOldRoot(retained, p); change != "" {
			drift = append(drift, change)
		}
	}
	return drift
}

// partitionUnderOldRoot describes p when the swap did not retain it or its
// detach is pending, and returns "" for a retained partition at rest.
func partitionUnderOldRoot(retained []uint32, p oldPartition) string {
	if !slices.Contains(retained, p.oid) {
		return fmt.Sprintf("%s (relation %d) attached", p.name, p.oid)
	}
	if p.detachPending {
		return fmt.Sprintf("%s has a DETACH PARTITION ... CONCURRENTLY pending", p.name)
	}
	return ""
}

// relationKind reads the relkind of relation oid.
func relationKind(ctx context.Context, tx pgx.Tx, oid uint32) (string, error) {
	var relkind string
	// INV: CO-9 — pg_catalog-qualified like every catalog read here.
	err := tx.QueryRow(ctx, `SELECT c.relkind::pg_catalog.text FROM pg_catalog.pg_class c WHERE c.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid`, oid).Scan(&relkind)
	if err != nil {
		return "", fmt.Errorf("read the kind of relation %d: %w", oid, err)
	}
	return relkind, nil
}

// readOldPartitions lists every partition under rootOID, at every depth,
// with whether its detach is pending.
func readOldPartitions(ctx context.Context, tx pgx.Tx, rootOID uint32) ([]oldPartition, error) {
	// INV: CO-9 — pg_catalog-qualified like every catalog read here.
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE tree(oid, detach_pending) AS (
			SELECT i.inhrelid, i.inhdetachpending
			  FROM pg_catalog.pg_inherits i
			 WHERE i.inhparent OPERATOR(pg_catalog.=) $1::pg_catalog.oid
			UNION ALL
			SELECT i.inhrelid, i.inhdetachpending
			  FROM pg_catalog.pg_inherits i
			  JOIN tree ON i.inhparent OPERATOR(pg_catalog.=) tree.oid
		)
		SELECT tree.oid, pg_catalog.concat(n.nspname, '.', c.relname), tree.detach_pending
		  FROM tree
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.oid
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		 ORDER BY 2`, rootOID)
	if err != nil {
		return nil, fmt.Errorf("read the partitions under relation %d: %w", rootOID, err)
	}
	partitions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (oldPartition, error) {
		var p oldPartition
		err := row.Scan(&p.oid, &p.name, &p.detachPending)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the partitions under relation %d: %w", rootOID, err)
	}
	return partitions, nil
}

package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// partitionIndex is one index in a partitioned index's tree, below the
// partitioned index itself.
type partitionIndex struct {
	schema string
	name   string
	// tableOID is the OID of the partition the index is on.
	tableOID uint32
}

// renamePartitionIndexes gives the partition indexes of the partitioned
// index oid, renamed from from to to, the names the partitioned index build
// derives from to. The build names each partition's index after the parent
// index (see derivedPartitionIndexName), and ALTER INDEX ... RENAME renames
// only the parent's, so without this a planned rename leaves every partition
// index carrying the old name. A later build under the old name, such as the
// next replacement of the same index, would then find those names attached
// to another partitioned index and refuse. Only an index that carries the
// name derived from from is renamed: one the build adopted keeps its own.
//
// It runs in the rename's transaction, after the parent's rename, so a
// failure rolls back the parent's rename too. A derived name another
// relation already holds is refused before anything in the tree is renamed.
// For an index that is not partitioned the tree is empty and nothing
// changes.
func renamePartitionIndexes(ctx context.Context, tx pgx.Tx, oid uint32, from, to string) error {
	tree, err := partitionIndexTree(ctx, tx, oid)
	if err != nil {
		return err
	}
	type rename struct{ from, to pgx.Identifier }
	var renames []rename
	for _, ix := range tree {
		if ix.name != derivedPartitionIndexName(from, ix.tableOID) {
			continue
		}
		target := pgx.Identifier{ix.schema, derivedPartitionIndexName(to, ix.tableOID)}
		var held *uint32
		if err := tx.QueryRow(ctx, `SELECT pg_catalog.to_regclass($1)::pg_catalog.oid`, target.Sanitize()).Scan(&held); err != nil {
			return fmt.Errorf("check whether %s is free for partition index %s: %w",
				target.Sanitize(), pgx.Identifier{ix.schema, ix.name}.Sanitize(), err)
		}
		if held != nil {
			return fmt.Errorf("%w: partition index %s is renamed to %s with its parent index, and another relation already holds that name; nothing was renamed, rename that relation and re-run",
				ErrRenamedIndexDrift, pgx.Identifier{ix.schema, ix.name}.Sanitize(), target.Sanitize())
		}
		renames = append(renames, rename{from: pgx.Identifier{ix.schema, ix.name}, to: target})
	}
	for _, r := range renames {
		if _, err := tx.Exec(ctx, "ALTER INDEX "+r.from.Sanitize()+" RENAME TO "+pgx.Identifier{r.to[1]}.Sanitize()); err != nil {
			return fmt.Errorf("rename partition index %s to %s: %w", r.from.Sanitize(), r.to.Sanitize(), err)
		}
	}
	return nil
}

// partitionIndexTree lists every index below the partitioned index oid in
// its partition tree, at every level, with the partition each is on.
func partitionIndexTree(ctx context.Context, tx pgx.Tx, oid uint32) ([]partitionIndex, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT n.nspname, c.relname, i.indrelid
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) tree
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.relid
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		  JOIN pg_catalog.pg_index i ON i.indexrelid OPERATOR(pg_catalog.=) c.oid
		 WHERE c.oid OPERATOR(pg_catalog.<>) $1::pg_catalog.oid
		 ORDER BY tree.level, c.oid`, oid)
	if err != nil {
		return nil, fmt.Errorf("list the partition indexes of index oid %d: %w", oid, err)
	}
	defer rows.Close()
	var tree []partitionIndex
	for rows.Next() {
		var ix partitionIndex
		if err := rows.Scan(&ix.schema, &ix.name, &ix.tableOID); err != nil {
			return nil, fmt.Errorf("read a partition index of index oid %d: %w", oid, err)
		}
		tree = append(tree, ix)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the partition indexes of index oid %d: %w", oid, err)
	}
	return tree, nil
}

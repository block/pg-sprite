package schemachange

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// fencedRelations names the relations the write fence of schema.table is
// on: the table itself and, when it is partitioned, every partition under
// it at every depth, a partition whose DETACH PARTITION ... CONCURRENTLY is
// pending included. The fence is a statement trigger, and PostgreSQL fires
// a statement trigger only for a statement that names the relation it is
// on: an INSERT, UPDATE, DELETE, or TRUNCATE that names a partition passes
// a fence on the root alone, so every partition carries one of its own.
func fencedRelations(ctx context.Context, tx pgx.Tx, schema, table string) ([]pgx.Identifier, error) {
	relations := []pgx.Identifier{{schema, table}}
	oid, err := resolveRelation(ctx, tx, schema, table)
	if err != nil {
		return nil, err
	}
	relkind, err := relationKind(ctx, tx, oid)
	if err != nil {
		return nil, err
	}
	if relkind != relkindPartitionedTable {
		return relations, nil
	}
	partitions, err := readInheritedPartitions(ctx, tx, oid)
	if err != nil {
		return nil, err
	}
	for _, p := range partitions {
		relations = append(relations, pgx.Identifier{p.namespace, p.relname})
	}
	return relations, nil
}

// sourceKind is the relkind the source of target has, with its name for a
// refusal: a partitioned table for a tree's root, an ordinary table for
// every other proof.
func sourceKind(target provenTable) (relkind, name string) {
	if target.Tree() {
		return relkindPartitionedTable, "a partitioned table"
	}
	return relkindOrdinaryTable, "a table"
}

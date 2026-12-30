package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// treeRenames is the plan for the partition half of a tree's swap (P8): for
// every partition the shadow tree pairs, the source partition takes its
// _old name and the shadow partition the name the source held, and each
// index on them does the same. Without it the live tree's partitions would
// wear shadow names, which breaks every operator, tool, and query that
// names a partition. It is read before any name moves, since it pairs the
// partitions' indexes through the root indexes' names, which the root's
// own rename changes.
type treeRenames struct {
	schema     string
	partitions []partitionRename
}

// partitionRename is one partition pair's renames.
type partitionRename struct {
	source, shadow       string
	sourceOID, shadowOID uint32
	indexes              []partitionIndexRename
}

// partitionIndexRename is one index on a source partition: the index on
// the shadow partition that takes its name, or "" when the gated statement
// dropped the root index it belongs to, so it ends with the old tree.
type partitionIndexRename struct {
	source, shadow string
}

// planTreeRenames reads, in tx, every index on every partition pair of
// tree and pairs a source partition's index with the shadow partition's
// index attached to the paired root index, rootIndexes being the root's
// own index pairing. It first refuses, CauseShadowPartitionLocal, a source
// partition that now carries anything of its own, as the build does: an
// index or statistics object created on a partition since the build has no
// shadow counterpart and would end with the old tree. So every index left
// is attached to a root index, and the server attaches a child of every
// root index to every partition; a paired root index with no child on a
// shadow partition is a tree the build did not make, and an
// ErrInvariantViolation.
func planTreeRenames(ctx context.Context, tx pgx.Tx, tree shadowTree, rootIndexes DependentPairing) (treeRenames, error) {
	// INV: ST-5
	if err := refusePartitionLocal(ctx, tx, tree.schema, tree.rootOID); err != nil {
		return treeRenames{}, err
	}
	roots, err := pairRootIndexOIDs(ctx, tx, tree, rootIndexes)
	if err != nil {
		return treeRenames{}, err
	}
	plan := treeRenames{schema: tree.schema}
	for _, p := range tree.partitions {
		sourceIndexes, err := readPartitionIndexes(ctx, tx, p.sourceOID)
		if err != nil {
			return treeRenames{}, err
		}
		shadowIndexes, err := readPartitionIndexes(ctx, tx, p.shadowOID)
		if err != nil {
			return treeRenames{}, err
		}
		shadowByRoot := make(map[uint32]string, len(shadowIndexes))
		for _, ix := range shadowIndexes {
			shadowByRoot[ix.root] = ix.name
		}
		rename := partitionRename{source: p.source, shadow: p.shadow, sourceOID: p.sourceOID, shadowOID: p.shadowOID}
		for _, ix := range sourceIndexes {
			shadowRoot, paired := roots[ix.root]
			if !paired {
				rename.indexes = append(rename.indexes, partitionIndexRename{source: ix.name})
				continue
			}
			shadow, ok := shadowByRoot[shadowRoot]
			if !ok {
				return treeRenames{}, fmt.Errorf("%w: shadow partition %s.%s has no index attached to the shadow root's pair of %s's index %s",
					ErrInvariantViolation, tree.schema, p.shadow, p.source, ix.name)
			}
			rename.indexes = append(rename.indexes, partitionIndexRename{source: ix.name, shadow: shadow})
		}
		plan.partitions = append(plan.partitions, rename)
	}
	return plan, nil
}

// partitionIndex is one index on a partition with the OID of the root
// index it is attached to, through every level; root is 0 for an index
// attached to none.
type partitionIndex struct {
	name string
	root uint32
}

// readPartitionIndexes lists the indexes on partition relid, by name.
func readPartitionIndexes(ctx context.Context, tx pgx.Tx, relid uint32) ([]partitionIndex, error) {
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	rows, err := tx.Query(ctx, `
		SELECT ic.relname::pg_catalog.text,
		       COALESCE(pg_catalog.pg_partition_root(ic.oid::pg_catalog.regclass)::pg_catalog.oid, 0)
		  FROM pg_catalog.pg_index ix
		  JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
		 WHERE ix.indrelid OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		 ORDER BY ic.relname`, relid)
	if err != nil {
		return nil, fmt.Errorf("read the indexes of relation %d: %w", relid, err)
	}
	indexes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (partitionIndex, error) {
		var ix partitionIndex
		err := row.Scan(&ix.name, &ix.root)
		return ix, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the indexes of relation %d: %w", relid, err)
	}
	return indexes, nil
}

// pairRootIndexOIDs maps each source root index rootIndexes pairs to its
// shadow root index, by OID, resolving both names in the tree's schema.
func pairRootIndexOIDs(ctx context.Context, tx pgx.Tx, tree shadowTree, rootIndexes DependentPairing) (map[uint32]uint32, error) {
	pairs := make(map[uint32]uint32, len(rootIndexes.Pairs))
	for _, pair := range rootIndexes.Pairs {
		source, err := resolveRelation(ctx, tx, tree.schema, pair.SourceName)
		if err != nil {
			return nil, err
		}
		shadow, err := resolveRelation(ctx, tx, tree.schema, pair.ShadowName)
		if err != nil {
			return nil, err
		}
		pairs[source] = shadow
	}
	return pairs, nil
}

// confirmNamesFree refuses, CauseNameTaken, a plan whose _old names
// for a source partition or one of its indexes some relation already
// wears, or whose index renames a constraint on the same partition
// already wears, before any name moves. Renaming an index that backs a
// constraint renames the constraint too, and a partition's constraint
// names are unique on it.
func (r treeRenames) confirmNamesFree(ctx context.Context, tx pgx.Tx) error {
	var wanted []string
	var constraints []partitionName
	for _, p := range r.partitions {
		dependents := make([]string, len(p.indexes))
		for i, ix := range p.indexes {
			dependents[i] = ix.source
		}
		wanted = append(wanted, oldNames(r.schema, p.source, dependents)...)
		constraints = append(constraints, p.indexNames(r.schema)...)
	}
	taken, err := takenNames(ctx, tx, r.schema, wanted)
	if err != nil {
		return err
	}
	takenOnPartitions, err := takenConstraintNames(ctx, tx, constraints)
	if err != nil {
		return err
	}
	taken = append(taken, takenOnPartitions...)
	// INV: ST-5
	if len(taken) > 0 {
		return refuse(CauseNameTaken, nil, "names cutover assigns to the retained partitions in %s are already taken: %s", r.schema, joinNames(taken))
	}
	return nil
}

// partitionName is a name an index on partition relation takes.
type partitionName struct {
	relation uint32
	name     string
}

// indexNames lists the names p's index renames give: each source index's
// _old name on the source partition, and each source index's name on the
// shadow partition whose index takes it.
func (p partitionRename) indexNames(schema string) []partitionName {
	var names []partitionName
	for _, ix := range p.indexes {
		names = append(names, partitionName{relation: p.sourceOID, name: OldDependentName(schema, p.source, ix.source)})
		if ix.shadow != "" {
			names = append(names, partitionName{relation: p.shadowOID, name: ix.source})
		}
	}
	return names
}

// takenConstraintNames returns, of names, those a constraint on the same
// relation already wears, as "name on relation oid".
func takenConstraintNames(ctx context.Context, tx pgx.Tx, names []partitionName) ([]string, error) {
	relations := make([]uint32, len(names))
	wanted := make([]string, len(names))
	for i, n := range names {
		relations[i], wanted[i] = n.relation, n.name
	}
	// INV: CO-9 — pg_catalog-qualified like every catalog read here.
	rows, err := tx.Query(ctx, `
		SELECT pg_catalog.concat(k.conname, ' on relation ', k.conrelid)
		  FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.oid[]), pg_catalog.unnest($2::pg_catalog.text[])) AS w(relation, name)
		  JOIN pg_catalog.pg_constraint k
		    ON k.conrelid OPERATOR(pg_catalog.=) w.relation AND k.conname OPERATOR(pg_catalog.=) w.name
		 ORDER BY 1`, relations, wanted)
	if err != nil {
		return nil, fmt.Errorf("check constraint names on the retained partitions: %w", err)
	}
	taken, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("check constraint names on the retained partitions: %w", err)
	}
	return taken, nil
}

// apply renames, in tx: every source partition index to its _old name,
// every source partition to its _old name, every shadow partition to its
// source partner's name, and every paired shadow partition index to its
// source partner's name. Index names are unique in the schema, so every
// source name is freed before a shadow object takes it. ALTER INDEX …
// RENAME carries a backing constraint's name with the index.
func (r treeRenames) apply(ctx context.Context, tx pgx.Tx) error {
	for _, p := range r.partitions {
		for _, ix := range p.indexes {
			if err := renameIndex(ctx, tx, r.schema, ix.source, OldDependentName(r.schema, p.source, ix.source)); err != nil {
				return err
			}
		}
	}
	for _, p := range r.partitions {
		if err := renameTable(ctx, tx, r.schema, p.source, OldName(r.schema, p.source)); err != nil {
			return err
		}
	}
	for _, p := range r.partitions {
		if err := renameTable(ctx, tx, r.schema, p.shadow, p.source); err != nil {
			return err
		}
	}
	for _, p := range r.partitions {
		for _, ix := range p.indexes {
			if ix.shadow == "" {
				continue
			}
			if err := renameIndex(ctx, tx, r.schema, ix.shadow, ix.source); err != nil {
				return err
			}
		}
	}
	return nil
}

// confirm reads the renamed tree back in tx and refuses, CauseSwapMismatch,
// unless every shadow partition, found by OID, wears its source partner's
// name, every source partition its _old name, and every source name a
// shadow index took is an index on that partner.
func (r treeRenames) confirm(ctx context.Context, tx pgx.Tx) error {
	var wrong []string
	for _, p := range r.partitions {
		if err := expectName(ctx, tx, p.shadowOID, p.source, &wrong); err != nil {
			return err
		}
		if err := expectName(ctx, tx, p.sourceOID, OldName(r.schema, p.source), &wrong); err != nil {
			return err
		}
		for _, ix := range p.indexes {
			if ix.shadow == "" {
				continue
			}
			on, err := indexedRelation(ctx, tx, r.schema, ix.source)
			if err != nil {
				return err
			}
			if on != p.shadowOID {
				wrong = append(wrong, fmt.Sprintf("index %s is on relation %d, not partition %s (%d)", ix.source, on, p.source, p.shadowOID))
			}
		}
	}
	// INV: ST-6
	if len(wrong) > 0 {
		return refuse(CauseSwapMismatch, nil, "the partitions in %s do not wear the names the swap gave them: %s", r.schema, strings.Join(wrong, "; "))
	}
	return nil
}

// expectName appends to wrong when relation oid is not named want.
func expectName(ctx context.Context, tx pgx.Tx, oid uint32, want string, wrong *[]string) error {
	var name *string
	// INV: CO-9 — pg_catalog-qualified like every catalog read here.
	err := tx.QueryRow(ctx, `SELECT (SELECT c.relname::pg_catalog.text FROM pg_catalog.pg_class c WHERE c.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid)`, oid).Scan(&name)
	if err != nil {
		return fmt.Errorf("read the name of relation %d: %w", oid, err)
	}
	switch {
	case name == nil:
		*wrong = append(*wrong, fmt.Sprintf("relation %d is gone, expected as %s", oid, want))
	case *name != want:
		*wrong = append(*wrong, fmt.Sprintf("relation %d is %s, expected %s", oid, *name, want))
	}
	return nil
}

// indexedRelation returns the OID of the relation the index named index in
// schema is on, or 0 when no such index exists.
func indexedRelation(ctx context.Context, tx pgx.Tx, schema, index string) (uint32, error) {
	var on *uint32
	// INV: CO-9 — pg_catalog-qualified like every catalog read here.
	err := tx.QueryRow(ctx, `
		SELECT (SELECT ix.indrelid
		          FROM pg_catalog.pg_index ix
		          JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
		          JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) ic.relnamespace
		         WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND ic.relname OPERATOR(pg_catalog.=) $2)`, schema, index).Scan(&on)
	if err != nil {
		return 0, fmt.Errorf("read the relation of index %s.%s: %w", schema, index, err)
	}
	if on == nil {
		return 0, nil
	}
	return *on, nil
}

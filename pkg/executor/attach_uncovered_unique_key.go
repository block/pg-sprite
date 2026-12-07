package executor

import (
	"context"
	"fmt"

	"github.com/block/pg-sprite/pkg/statement"
)

// The index step gives a partitioned table to attach each unique index and
// key of the parent through the partitioned index or key build, which
// refuses one whose plain key columns do not contain the partition key of
// the table or of a sub-partitioned partition below it: PostgreSQL could
// never build it there, and the ATTACH could never adopt it. The step runs
// only after the bound proof and the NOT NULLs were added and validated
// over the whole tree, but the refusal depends on the catalog alone, so the
// attach decides it before it gives the table anything.

// requireAttachUniqueKeys refuses a partitioned table to attach, at tableOID
// under the table's schema and name, when a unique index or key of the
// parent does not contain the partition key of the table or of a
// sub-partitioned partition below it, with the *UniqueIndexPartitionKeyError
// the index step would return for it, naming the index under the name the
// step would give the table's.
func requireAttachUniqueKeys(ctx context.Context, q querier, parentOID uint32, table attachTable) error {
	parent, err := readParentIndexes(ctx, q, parentOID)
	if err != nil {
		return err
	}
	target := indexTarget{tableOID: table.oid, schema: table.schema, table: table.name}
	tree, err := listPartitionTree(ctx, q, table.oid)
	if err != nil {
		return err
	}
	for _, pi := range parent {
		name, elems, unique, err := attachUniqueKeyElements(pi, table)
		if err != nil {
			return err
		}
		if !unique {
			continue
		}
		if err := readUncoveredPartitionKeys(ctx, q, table.schema, name, elems, keyedTables(target, tree)); err != nil {
			return err
		}
	}
	return nil
}

// attachUniqueKeyElements is the name the index step gives the table's index
// for the parent index pi and the plain key elements the step checks
// against the tree's partition keys, as the partitioned key build takes a
// PRIMARY KEY or UNIQUE constraint and the partitioned index build a unique
// index that backs none. unique is false for an index that is not unique,
// an exclusion constraint's included, which no partition key constrains.
func attachUniqueKeyElements(pi parentIndex, table attachTable) (name string, elems []statement.IndexKeyElement, unique bool, err error) {
	if pi.contype == "p" || pi.contype == "u" {
		return derivedPartitionIndexName(pi.constraint, table.oid), plainKeyElements(pi.columns), true, nil
	}
	if !pi.facts.unique {
		return "", nil, false, nil
	}
	name = derivedPartitionIndexName(pi.facts.name, table.oid)
	createSQL, err := statement.PartitionIndex(pi.facts.def, table.schema, table.name, name, statement.PartitionIndexOnly)
	if err != nil {
		return "", nil, false, fmt.Errorf("make the index statement for %s: %w", table.qualified(), err)
	}
	if elems, err = statement.IndexKeyElements(createSQL); err != nil {
		return "", nil, false, fmt.Errorf("read the key columns of index %s: %w", qualifiedName(table.schema, name), err)
	}
	return name, elems, true, nil
}

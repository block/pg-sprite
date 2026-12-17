package executor

import (
	"context"
	"fmt"
)

// The index step refuses a parent index or key it cannot give the table: an
// EXCLUDE constraint's index, a DEFERRABLE key, and a key whose index is not
// the plain unique btree index on its columns. Each refusal depends on the
// catalog alone, but the step runs only after the bound proof and the NOT
// NULLs were added and validated, so the attach decides them before it
// gives the table anything, the online create before it creates the table,
// and their dry runs do too. The index step keeps its own checks, for a
// parent index added or changed since.

// requireAttachIndexesSupported refuses, with errAttachIndexUnsupported, the
// first parent index, in OID order, that the index step would refuse for
// table. It reads both index lists and pairs them as the step does
// (pairAttachIndexes), so a key a partitioned table already has, which the
// step takes as found without checking it, passes here too.
func requireAttachIndexesSupported(ctx context.Context, q querier, parentOID uint32, table partitionNode) error {
	s, err := readAttachIndexState(ctx, q, parentOID, table)
	if err != nil {
		return err
	}
	paired := pairAttachIndexes(s)
	for i, pi := range s.parent {
		// The step takes a partitioned table's own key as found, but never
		// an exclusion constraint.
		if pi.contype != "x" && table.subPartitioned() && paired[i] != 0 {
			continue
		}
		if err := refuseUnattachableIndex(ctx, q, pi, table); err != nil {
			return err
		}
	}
	return nil
}

// requireCreatedPartitionIndexesSupported is requireAttachIndexesSupported
// for the online create of a partition, before it creates the table. The
// create makes the table LIKE the parent, a plain table with the parent's
// column names, which is all the key check reads of the table, so the
// parent's own columns stand in for the table's.
func requireCreatedPartitionIndexesSupported(ctx context.Context, q querier, parent partitionNode) error {
	indexes, err := readParentIndexes(ctx, q, parent.oid)
	if err != nil {
		return err
	}
	for _, pi := range indexes {
		if err := refuseUnattachableIndex(ctx, q, pi, parent); err != nil {
			return err
		}
	}
	return nil
}

// refuseUnattachableIndex refuses the parent index pi when the index step
// would refuse it for a table with table's columns: an exclusion
// constraint's index, or a key readAttachKeySpec refuses. An index that
// backs no constraint is one the step builds or finds, whatever its
// definition.
func refuseUnattachableIndex(ctx context.Context, q querier, pi parentIndex, table partitionNode) error {
	switch pi.contype {
	case "x":
		return attachExclusionRefusal(pi)
	case "":
		return nil
	}
	_, err := readAttachKeySpec(ctx, q, pi, table)
	return err
}

// attachExclusionRefusal refuses the parent index pi, which backs an
// exclusion constraint: the step gives the table no EXCLUDE constraint.
func attachExclusionRefusal(pi parentIndex) error {
	return fmt.Errorf("%w: index %s backs an exclusion constraint", errAttachIndexUnsupported, pi.facts.name)
}

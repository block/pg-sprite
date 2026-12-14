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
// gives the table anything, and its dry run does too. The index step keeps
// its own checks, for a parent index added or changed since.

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
		switch {
		case pi.contype == "x":
			return attachExclusionRefusal(pi)
		case pi.contype == "":
			// An index that backs no constraint is one the step builds or
			// finds, whatever its definition.
		case table.subPartitioned() && paired[i] != 0:
			// The step takes a partitioned table's own key as found.
		default:
			if _, err := readAttachKeySpec(ctx, q, pi, table); err != nil {
				return err
			}
		}
	}
	return nil
}

// attachExclusionRefusal refuses the parent index pi, which backs an
// exclusion constraint: the step gives the table no EXCLUDE constraint.
func attachExclusionRefusal(pi parentIndex) error {
	return fmt.Errorf("%w: index %s backs an exclusion constraint", errAttachIndexUnsupported, pi.facts.name)
}

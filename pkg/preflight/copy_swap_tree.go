package preflight

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotPartitionTree is returned by CheckCopySwapTree for a table outside
// any partition or inheritance tree: a plain table is proven by
// CheckCopySwap.
var ErrNotPartitionTree = errors.New("not the root of a partition tree")

// CheckCopySwapTree runs the copy-and-swap admission checks for the root of
// a declarative partition tree, in CheckCopySwap's order, and returns the
// CopySwapTarget they mint, whose Tree reports true. The root is held to
// every rule a plain table is, judged across its partitions (see
// gatherCopySwapPartitionFacts), less the one cause that names it a
// partitioned table, and to one a plain table has no part in: no more leaf
// partitions than env.MaxPartitions. The disk check sizes the whole tree.
// The statistics-access check reads the root's own extended statistics: a
// partition's own statistics object is one the shadow tree does not carry,
// so the shadow build refuses the tree for it before creating anything.
// A partition, a member of an inheritance tree, and a root with any other
// cause are refused as CheckCopySwapShape refuses them; a table in no tree
// is ErrNotPartitionTree.
func CheckCopySwapTree(ctx context.Context, pool *pgxpool.Pool, schema, table string, env CopySwapEnvironment) (CopySwapTarget, error) {
	role, err := CheckPrivileges(ctx, pool, schema, table, Requirement{Tier: TierCopyAndSwap, LogicalDecoding: env.LogicalDecoding})
	if err != nil {
		return CopySwapTarget{}, err
	}
	if role.Tier() != TierCopyAndSwap || role.Owner() == "" {
		return CopySwapTarget{}, fmt.Errorf("%w: tier %q, owner %q", ErrCopySwapProofMismatch, role.Tier(), role.Owner())
	}
	// The shape check of CheckCopySwapShape, decided for a tree root by
	// copySwapTreeShapeError against the leaf ceiling.
	facts, err := gatherCopySwapShapeFacts(ctx, pool, schema, table)
	if err != nil {
		return CopySwapTarget{}, err
	}
	if err := copySwapTreeShapeError(facts, table, env.MaxPartitions); err != nil {
		return CopySwapTarget{}, err
	}
	// INV: ST-6, RF-1, RF-2, RF-3
	shape := mintCopySwapShape(facts, table, role, true)
	shape.maxPartitions = env.MaxPartitions
	if err := CheckCopySwapStatisticsAccess(ctx, pool, schema, table, role); err != nil {
		return CopySwapTarget{}, err
	}
	return CheckCopySwapEnvironment(ctx, pool, shape, env)
}

// RecheckCopySwapTreeShape is RecheckCopySwapShape for a proof
// CheckCopySwapTree minted: inside the caller's transaction it re-reads the
// root's shape facts and refuses the root when its OID changed, when it
// now has a shape cause the tree check refuses, more leaves than the
// ceiling it was admitted under included, or when its primary key is no
// longer the proof's. A plain table's proof is ErrCopySwapProofMismatch:
// RecheckCopySwapShape rechecks it.
func RecheckCopySwapTreeShape(ctx context.Context, tx pgx.Tx, target CopySwapTarget) error {
	if !target.tree {
		return fmt.Errorf("%w: %s is not the root of a partition tree", ErrCopySwapProofMismatch, qualifiedName(target.schema, target.table))
	}
	facts, err := gatherCopySwapShapeFacts(ctx, tx, target.schema, target.table)
	if err != nil {
		return err
	}
	if facts.oid != target.oid {
		return fmt.Errorf("%w: relation OID changed from %d to %d", ErrCopySwapProofMismatch, target.oid, facts.oid)
	}
	if err := copySwapTreeShapeError(facts, target.table, target.maxPartitions); err != nil {
		return err
	}
	return requireProvenKey(facts, target)
}

// AdmitLeafCount refuses, as RecheckCopySwapTreeShape does, a tree of more
// leaves than the ceiling the proof was admitted under. A recheck counts
// the leaves in one read and a shadow build lists them in another, so the
// build holds the list it is about to mirror to the ceiling too: a
// partition attached between the two reads cannot carry the tree past it.
func (t CopySwapTarget) AdmitLeafCount(leaves int64) error {
	if cause, refused := refusePartitionCount(leaves, t.maxPartitions); refused {
		return shapeErrorFrom(copySwapShapeFacts{}, []CopySwapShapeCause{cause})
	}
	return nil
}

// copySwapTreeShapeError decides a tree target: a table in no tree is
// ErrNotPartitionTree; a declarative root is refused for every shape cause
// but CopySwapCausePartitioned, which names what this check admits, and
// for more leaves than maxPartitions, decided after them; any other tree
// member keeps every cause, that one included.
func copySwapTreeShapeError(f copySwapShapeFacts, table string, maxPartitions int) error {
	if !f.inPartitionOrInheritanceTree() {
		return fmt.Errorf("%w: %s is a plain table", ErrNotPartitionTree, qualifiedName(f.schema, table))
	}
	causes := refuseCopySwapShape(f)
	if f.isTreeRoot() {
		causes = withoutCause(causes, CopySwapCausePartitioned)
		if cause, refused := refusePartitionCount(f.leafPartitions, maxPartitions); refused {
			causes = append(causes, cause)
		}
	}
	return shapeErrorFrom(f, causes)
}

// refusePartitionCount refuses a tree with more leaves than the ceiling,
// DefaultMaxPartitions for zero, and refuses a negative ceiling, which is
// the caller's wiring error whatever the tree holds.
func refusePartitionCount(leaves int64, maxPartitions int) (CopySwapShapeCause, bool) {
	if maxPartitions < 0 {
		return CopySwapShapeCause{
			Cause:    CopySwapCausePartitionCount,
			Detail:   fmt.Sprintf("the leaf partition ceiling is %d; a run must pass a positive ceiling, or zero for the default of %d", maxPartitions, DefaultMaxPartitions),
			NextStep: "pass a ceiling that is not negative",
		}, true
	}
	ceiling := maxPartitions
	if ceiling == 0 {
		ceiling = DefaultMaxPartitions
	}
	if leaves <= int64(ceiling) {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause:  CopySwapCausePartitionCount,
		Detail: fmt.Sprintf("the tree has %d leaf partitions, more than the ceiling of %d", leaves, ceiling),
		NextStep: "copy-and-swap copies every leaf and renames each one under the swap's lock on the whole tree; " +
			"raise the ceiling to at least " + fmt.Sprint(leaves) + " if the server's lock table has room for the swap, or " + anotherWay,
	}, true
}

// withoutCause is causes less every one carrying cause, in order.
func withoutCause(causes []CopySwapShapeCause, cause CopySwapRefusalCause) []CopySwapShapeCause {
	var kept []CopySwapShapeCause
	for _, c := range causes {
		if c.Cause != cause {
			kept = append(kept, c)
		}
	}
	return kept
}

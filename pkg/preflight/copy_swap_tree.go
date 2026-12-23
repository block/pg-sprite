package preflight

import (
	"context"
	"errors"
	"fmt"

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
// partitioned table, and the disk check sizes the whole tree. The
// statistics-access check reads the root's own extended statistics: a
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
	shape, err := checkCopySwapTreeShape(ctx, pool, schema, table, role)
	if err != nil {
		return CopySwapTarget{}, err
	}
	if err := CheckCopySwapStatisticsAccess(ctx, pool, schema, table, role); err != nil {
		return CopySwapTarget{}, err
	}
	return CheckCopySwapEnvironment(ctx, pool, shape, env)
}

// checkCopySwapTreeShape is CheckCopySwapShape for a tree root: the same
// facts, decided by copySwapTreeShapeError, minting a shape whose Tree
// reports true.
func checkCopySwapTreeShape(ctx context.Context, pool *pgxpool.Pool, schema, table string, role PrivilegedRole) (CopySwapShape, error) {
	if role.Tier() != TierCopyAndSwap || role.Owner() == "" {
		return CopySwapShape{}, fmt.Errorf("%w: tier %q, owner %q", ErrCopySwapProofMismatch, role.Tier(), role.Owner())
	}
	facts, err := gatherCopySwapShapeFacts(ctx, pool, schema, table)
	if err != nil {
		return CopySwapShape{}, err
	}
	if err := copySwapTreeShapeError(facts, table); err != nil {
		return CopySwapShape{}, err
	}
	// INV: ST-6, RF-1, RF-2, RF-3
	return mintCopySwapShape(facts, table, role, true), nil
}

// copySwapTreeShapeError decides a tree target: a table in no tree is
// ErrNotPartitionTree; a declarative root is refused for every shape cause
// but CopySwapCausePartitioned, which names what this check admits; any
// other tree member keeps every cause, that one included.
func copySwapTreeShapeError(f copySwapShapeFacts, table string) error {
	if !f.inPartitionOrInheritanceTree() {
		return fmt.Errorf("%w: %s is a plain table", ErrNotPartitionTree, qualifiedName(f.schema, table))
	}
	causes := refuseCopySwapShape(f)
	if f.isTreeRoot() {
		causes = withoutCause(causes, CopySwapCausePartitioned)
	}
	return shapeErrorFrom(f, causes)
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

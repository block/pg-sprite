package checksum

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/internal/chunksql"
	"github.com/block/pg-sprite/pkg/preflight"
)

// checkSource refuses a shadow whose source is not what the target's copy
// copied from: a plain table's shadow is the table's own, in its schema. A
// partition tree's root holds no rows, so its copy and its verification
// both run one partition at a time (P7), each with a shadow that pairs a
// partition of the tree, in the root's schema, with its shadow partition;
// a shadow that pairs the root itself is refused. That the source is a
// partition of this tree, and the shadow a partition of another, is a
// catalog fact, which every guarded transaction confirms
// (confirmPartitionPair).
func checkSource(target preflight.CopySwapTarget, shadow copier.Shadow) error {
	// INV: ST-6
	if shadow.Schema() != target.Schema() {
		return fmt.Errorf("%w (ST-6): shadow is for %s.%s, proof is for %s.%s", ErrInvariantViolation, shadow.Schema(), shadow.SourceTable(), target.Schema(), target.Table())
	}
	if !target.Tree() {
		if shadow.SourceTable() != target.Table() {
			return fmt.Errorf("%w (ST-6): shadow is for %s.%s, proof is for %s.%s", ErrInvariantViolation, shadow.Schema(), shadow.SourceTable(), target.Schema(), target.Table())
		}
		return nil
	}
	if shadow.SourceTable() == target.Table() {
		return fmt.Errorf("%w (ST-6): shadow of %s.%s pairs the partition tree's root, which holds no rows; a tree is verified one partition at a time", ErrInvariantViolation, target.Schema(), target.Table())
	}
	return nil
}

// confirmPartitionPair refuses to read or repair a partition tree's pair
// unless, read in the pass's own transaction after both relations are
// locked and proven by OID, the source is still a leaf partition of the
// proven tree and the shadow a leaf partition of another tree. A source
// detached from the tree no longer holds the tree's rows, so a clean read
// of it vouches for nothing the swap will serve; a shadow that is a
// partition of the source tree would put a repair's deletes and recopy into
// live rows.
func (v *Verifier) confirmPartitionPair(ctx context.Context, tx pgx.Tx) error {
	// INV: ST-6
	sourceInTree, shadowLeaf, err := chunksql.PartitionPair(ctx, tx, v.target.OID(), v.shadow.SourceOID(), v.shadow.ShadowOID())
	if err != nil {
		return fmt.Errorf("read the partition pair %s and %s of %s.%s: %w", v.shadow.SourceTable(), v.shadow.ShadowTable(), v.target.Schema(), v.target.Table(), err)
	}
	if !sourceInTree {
		return fmt.Errorf("%w (ST-6): source %s.%s is not a leaf partition of the tree rooted at %s.%s",
			ErrInvariantViolation, v.shadow.Schema(), v.shadow.SourceTable(), v.target.Schema(), v.target.Table())
	}
	if !shadowLeaf {
		return fmt.Errorf("%w (ST-6): shadow %s.%s is not a leaf partition outside the tree rooted at %s.%s",
			ErrInvariantViolation, v.shadow.Schema(), v.shadow.ShadowTable(), v.target.Schema(), v.target.Table())
	}
	return nil
}

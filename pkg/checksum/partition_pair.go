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

// confirmPartitionPair refuses to read, repair, or compare the carried
// keys of a partition tree's pair unless, read in the caller's transaction
// after both relations are locked and proven by OID, the facts the copier
// confirmed for the pair still hold: the root's proven name names the
// proven root, the source is a leaf partition of that tree, the shadow is
// no partition of it but a leaf partition of another tree, and the two are
// bounded alike at every level. A source detached from the tree no longer
// holds the tree's rows, so a clean read of it vouches for nothing the swap
// will serve; a shadow that is a partition of the source tree would put a
// repair's deletes and recopy into live rows; a shadow leaf bounded
// otherwise than its source is another leaf's counterpart.
func confirmPartitionPair(ctx context.Context, tx pgx.Tx, target preflight.CopySwapTarget, shadow copier.Shadow) error {
	// INV: ST-6, LK-1
	p, err := chunksql.PartitionPair(ctx, tx, chunksql.Pair{
		Root: target.OID(), Schema: target.Schema(), Table: target.Table(),
		Source: shadow.SourceOID(), Shadow: shadow.ShadowOID(),
	})
	if err != nil {
		return fmt.Errorf("read the partition pair %s and %s of %s.%s: %w", shadow.SourceTable(), shadow.ShadowTable(), target.Schema(), target.Table(), err)
	}
	if problem := pairProblem(target, shadow, p); problem != "" {
		return fmt.Errorf("%w (ST-6): %s", ErrInvariantViolation, problem)
	}
	return nil
}

// pairProblem names the first fact of p that does not hold, or is empty.
func pairProblem(target preflight.CopySwapTarget, shadow copier.Shadow, p chunksql.PairFacts) string {
	switch {
	case !p.RootNamed:
		return fmt.Sprintf("%s.%s is no longer the root the proof was minted for, relation %d", target.Schema(), target.Table(), target.OID())
	case !p.SourceLeaf:
		return fmt.Sprintf("source %s.%s is not a leaf partition of the tree rooted at %s.%s", shadow.Schema(), shadow.SourceTable(), target.Schema(), target.Table())
	case p.ShadowInSourceTree:
		return fmt.Sprintf("shadow %s.%s is a partition of the tree rooted at %s.%s, which it verifies", shadow.Schema(), shadow.ShadowTable(), target.Schema(), target.Table())
	case !p.ShadowLeaf:
		return fmt.Sprintf("shadow %s.%s is not a leaf partition of another tree", shadow.Schema(), shadow.ShadowTable())
	case !p.SameBounds:
		return fmt.Sprintf("shadow %s.%s is not bounded as source %s.%s is at every level of its tree", shadow.Schema(), shadow.ShadowTable(), shadow.Schema(), shadow.SourceTable())
	}
	return ""
}

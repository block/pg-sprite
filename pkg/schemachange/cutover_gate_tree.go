package schemachange

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// GateCutoverTree is GateCutover for the shadow of a partition tree, which
// BuildShadowTree built or InspectShadowTree derived. The roots hold no
// rows, so the data proof is one verified shadow per leaf pair the build
// proved, each held to the checks GateCutover makes of a plain table's, and
// all of them together to leaving no more keys for the swap than one pass
// may. In the same read-only transaction it runs the roots' ST-5
// checklist, refuses a tree whose partitions changed since the build
// (partition-tree-drift) or a partition its shadow partition no longer
// mirrors (cutover-fidelity-drift), and plans the renames of every
// partition and its indexes across the swap, refusing a name one of them
// must take that something else holds. A plain table's proof is
// preflight.ErrNotPartitionTree: GateCutover gates it.
//
// The caller holds the per-table lock on the root (LK-1).
func GateCutoverTree(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, built BuiltShadow, leaves []checksum.VerifiedShadow, opts Options) (CutoverReady, error) {
	if built.ShadowTable() != "" && !built.target.Tree() {
		return CutoverReady{}, fmt.Errorf("%w: %s.%s, whose cutover GateCutover gates", preflight.ErrNotPartitionTree, built.Schema(), built.SourceTable())
	}
	if err := opts.validate(); err != nil {
		return CutoverReady{}, err
	}
	if err := checkTreeCutoverProofs(built, leaves); err != nil {
		return CutoverReady{}, err
	}
	if err := requireTableLock(lock, built.Schema(), built.SourceTable()); err != nil {
		return CutoverReady{}, err
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	ready, err := gateCutover(ctx, pool, lock, built, opts, func(tx pgx.Tx) (CutoverReady, error) {
		return gateTreeCutoverTx(ctx, tx, built, leaves)
	})
	if err != nil {
		return CutoverReady{}, lockLossCause(lock, err)
	}
	return ready, nil
}

// gateTreeCutoverTx is the tree's checklist: the roots' checklist, then the
// tree's partitions as the build paired them, then the partition renames
// the swap will make, planned from the root index pairing the checklist
// just read.
func gateTreeCutoverTx(ctx context.Context, tx pgx.Tx, built BuiltShadow, leaves []checksum.VerifiedShadow) (CutoverReady, error) {
	ready, err := gateCutoverTx(ctx, tx, built)
	if err != nil {
		return CutoverReady{}, err
	}
	// INV: ST-6
	if err := checkTreeDrift(ctx, tx, built.tree); err != nil {
		return CutoverReady{}, err
	}
	if err := confirmPartitionFidelity(ctx, tx, built.tree); err != nil {
		return CutoverReady{}, err
	}
	renames, err := planTreeRenames(ctx, tx, built.tree, ready.indexes)
	if err != nil {
		return CutoverReady{}, err
	}
	// INV: ST-5
	if err := renames.confirmNamesFree(ctx, tx); err != nil {
		return CutoverReady{}, err
	}
	ready.leaves = slices.Clone(leaves)
	ready.partitions = renames
	return ready, nil
}

// checkTreeCutoverProofs refuses leaf proofs that cannot describe one
// verified copy of the tree: an empty built shadow; a proof for a pair the
// build did not prove, or for one already proven; a leaf pair with no
// proof; any proof checkVerifiedPair refuses; or proofs that leave, between
// them, more keys for the swap than one pass may leave, since the swap
// compares every carried key of every leaf under one ACCESS EXCLUSIVE lock.
func checkTreeCutoverProofs(built BuiltShadow, leaves []checksum.VerifiedShadow) error {
	// INV: CO-1
	if built.ShadowTable() == "" {
		return refuse(CauseCutoverUnverified, nil, "built shadow proof is empty")
	}
	unproven := make(map[uint32]LeafShadow)
	for _, leaf := range built.Leaves() {
		unproven[leaf.SourceOID()] = leaf
	}
	carried := 0
	for _, verified := range leaves {
		leaf, ok := unproven[verified.SourceOID()]
		if !ok {
			return refuse(CauseCutoverUnverified, nil, "verified shadow proof for %s.%s into %s is not for a leaf pair of %s.%s the build proved, or is not the only one for it",
				verified.Schema(), verified.Table(), verified.Shadow(), built.Schema(), built.SourceTable())
		}
		if err := checkVerifiedPair(leaf, verified); err != nil {
			return err
		}
		delete(unproven, verified.SourceOID())
		carried += len(verified.Carried())
	}
	if len(unproven) > 0 {
		return refuse(CauseCutoverUnverified, nil, "no verified shadow proof for leaves of %s.%s: %s", built.Schema(), built.SourceTable(), joinNames(unprovenLeaves(built, unproven)))
	}
	if carried > checksum.MaxCarryKeys {
		return refuse(CauseCutoverUnverified, nil, "verified shadow proofs leave %d keys of %s.%s for the swap to compare, more than the %d a pass may leave",
			carried, built.Schema(), built.SourceTable(), checksum.MaxCarryKeys)
	}
	return nil
}

// unprovenLeaves names the source leaves in unproven, in the order the
// build lists them.
func unprovenLeaves(built BuiltShadow, unproven map[uint32]LeafShadow) []string {
	var names []string
	for _, leaf := range built.Leaves() {
		if _, ok := unproven[leaf.SourceOID()]; ok {
			names = append(names, leaf.SourceTable())
		}
	}
	return names
}

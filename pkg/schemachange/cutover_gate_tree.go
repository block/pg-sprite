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
// checklist, refuses a tree whose partitions or shadow partitions changed
// since the build (partition-tree-drift) or a shadow partition that now
// carries something of its own (cutover-schema-drift), and plans the
// renames of every partition and its indexes across the swap, refusing a
// name one of them must take that something else holds. A plain table's
// proof is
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
// tree's partitions and shadow partitions as the build paired them, what
// a shadow partition carries of its own, and their grants, then the
// partition renames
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
	if err := checkShadowTreeDrift(ctx, tx, built.tree); err != nil {
		return CutoverReady{}, err
	}
	if err := refuseShadowPartitionLocal(ctx, tx, built.tree); err != nil {
		return CutoverReady{}, err
	}
	// INV: ST-5 — planTreeRenames refuses what a partition carries of its
	// own; its grants are compared with its shadow partition's here.
	if err := requirePartitionGrants(ctx, tx, built.tree); err != nil {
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
// proof; any proof checkVerifiedPair refuses; or, CauseCutoverCarryExceeded,
// proofs that leave between them more keys for the swap than one pass may
// leave, since the swap compares every carried key of every leaf under one
// ACCESS EXCLUSIVE lock. Each proof alone is within the bound, so the sum
// past it is write load on the leaves, not a proof the engine could not
// have minted.
func checkTreeCutoverProofs(built BuiltShadow, leaves []checksum.VerifiedShadow) error {
	// INV: CO-1
	if built.ShadowTable() == "" {
		return refuse(CauseCutoverUnverified, nil, "built shadow proof is empty")
	}
	proofs := newLeafProofs(built)
	carried := 0
	for _, verified := range leaves {
		leaf, err := proofs.take(verified)
		if err != nil {
			return err
		}
		if err := checkVerifiedPair(leaf, verified); err != nil {
			return err
		}
		carried += len(verified.Carried())
	}
	if len(proofs.unproven) > 0 {
		return refuse(CauseCutoverUnverified, nil, "no verified shadow proof for leaves of %s.%s: %s", built.Schema(), built.SourceTable(), joinNames(unprovenLeaves(built, proofs.unproven)))
	}
	if carried > checksum.MaxCarryKeys {
		return refuse(CauseCutoverCarryExceeded, nil, "verified shadow proofs leave %d keys of %s.%s for the swap to compare, more than the %d a pass may leave; "+
			"verify the leaves again once writes to those keys settle", carried, built.Schema(), built.SourceTable(), checksum.MaxCarryKeys)
	}
	return nil
}

// leafProofs matches verified proofs to the leaf pairs a build proved, by
// source OID, each pair once.
type leafProofs struct {
	built    BuiltShadow
	unproven map[uint32]LeafShadow
	proven   map[uint32]bool
}

// newLeafProofs starts with every leaf pair of built unproven.
func newLeafProofs(built BuiltShadow) leafProofs {
	p := leafProofs{built: built, unproven: make(map[uint32]LeafShadow), proven: make(map[uint32]bool)}
	for _, leaf := range built.Leaves() {
		p.unproven[leaf.SourceOID()] = leaf
	}
	return p
}

// take marks the leaf pair verified proves as proven and returns it,
// refusing a second proof for a pair, and a proof for no pair the build
// proved, each with its own message.
func (p leafProofs) take(verified checksum.VerifiedShadow) (LeafShadow, error) {
	oid := verified.SourceOID()
	if p.proven[oid] {
		return LeafShadow{}, refuse(CauseCutoverUnverified, nil, "a second verified shadow proof for leaf %s.%s into %s", verified.Schema(), verified.Table(), verified.Shadow())
	}
	leaf, ok := p.unproven[oid]
	if !ok {
		return LeafShadow{}, refuse(CauseCutoverUnverified, nil, "verified shadow proof for %s.%s into %s is not for a leaf pair of %s.%s the build proved",
			verified.Schema(), verified.Table(), verified.Shadow(), p.built.Schema(), p.built.SourceTable())
	}
	delete(p.unproven, oid)
	p.proven[oid] = true
	return leaf, nil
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

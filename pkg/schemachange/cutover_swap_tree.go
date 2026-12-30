package schemachange

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/preflight"
)

// verifiedPair is one verified copy the swap stands on: a plain table and
// its shadow, or one leaf pair of a partition tree, with the proof a
// verification pass minted for it.
type verifiedPair struct {
	pair     copier.Shadow
	verified checksum.VerifiedShadow
}

// verifiedPairs is every verified copy the ready proof stands on: the
// plain table's one, or a tree's leaf pairs, each with its own proof, in
// the order the gate was handed the proofs. The gate has already matched
// every leaf proof to a leaf pair the build proved.
func (r CutoverReady) verifiedPairs() []verifiedPair {
	if !r.built.target.Tree() {
		return []verifiedPair{{pair: r.built, verified: r.verified}}
	}
	leaves := make(map[uint32]LeafShadow)
	for _, leaf := range r.built.Leaves() {
		leaves[leaf.SourceOID()] = leaf
	}
	pairs := make([]verifiedPair, 0, len(r.leaves))
	for _, verified := range r.leaves {
		pairs = append(pairs, verifiedPair{pair: leaves[verified.SourceOID()], verified: verified})
	}
	return pairs
}

// live reports whether any proof the swap stands on was minted by a live
// pass, so the stream still carries changes that proof does not cover and
// the swap's drain must apply them.
func (r CutoverReady) live() bool {
	for _, p := range r.verifiedPairs() {
		if p.verified.Live() {
			return true
		}
	}
	return false
}

// liveProof names, for the undrained refusal, the proof a live pass
// minted: a plain table's one proof, or at least one of a tree's leaf
// proofs, some of which a quiesced pass may have minted.
func (r CutoverReady) liveProof() string {
	if r.built.target.Tree() {
		return "at least one verified leaf proof"
	}
	return "the verified shadow proof"
}

// checkReadyProofs re-checks the data proofs a ready proof carries before
// any connection opens: a tree's leaf proofs as GateCutoverTree checked
// them, a plain table's proof as GateCutover did.
func checkReadyProofs(ready CutoverReady) error {
	if ready.built.target.Tree() {
		return checkTreeCutoverProofs(ready.built, ready.leaves)
	}
	return checkCutoverProofs(ready.built, ready.verified)
}

// recheckSwapShape re-reads the source's shape under the swap lock with the
// recheck that matches its proof: a tree's root against the tree rules and
// its leaf ceiling, a plain table against the plain rules.
func recheckSwapShape(ctx context.Context, tx pgx.Tx, built BuiltShadow) error {
	if built.target.Tree() {
		return preflight.RecheckCopySwapTreeShape(ctx, tx, built.target)
	}
	return preflight.RecheckCopySwapShape(ctx, tx, built.target)
}

// regate re-runs the gate's checklist inside the swap transaction and
// returns the ready proof read under the lock, carrying the data proofs the
// gate accepted: a tree's checklist also re-reads its partitions and
// re-plans their renames.
func regate(ctx context.Context, tx pgx.Tx, ready CutoverReady) (CutoverReady, error) {
	if ready.built.target.Tree() {
		return gateTreeCutoverTx(ctx, tx, ready.built, ready.leaves)
	}
	fresh, err := gateCutoverTx(ctx, tx, ready.built)
	fresh.verified = ready.verified
	return fresh, err
}

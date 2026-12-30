package schemachange

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// reconcilePair is one pair of tables a reconcile clears and recopies: a
// plain table and its shadow, or one leaf of a tree and its shadow leaf,
// with the verifier whose pass recopies it.
type reconcilePair struct {
	shadow   copier.Shadow
	verifier *checksum.Verifier
}

// newReconcilePairs lists the pairs a reconcile of target repairs: the
// built shadow itself for a plain table, every leaf pair in the build's
// order for a tree, since a tree's rows live in its leaves alone.
func newReconcilePairs(target preflight.CopySwapTarget, built BuiltShadow, lock *dbconn.TableLockSession, opts checksum.Options) ([]reconcilePair, error) {
	shadows := pairShadows(target, built)
	pairs := make([]reconcilePair, 0, len(shadows))
	for _, shadow := range shadows {
		verifier, err := checksum.NewVerifier(target, shadow, lock, opts)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, reconcilePair{shadow: shadow, verifier: verifier})
	}
	return pairs, nil
}

// pairShadows is the built shadow for a plain table and its leaf pairs, in
// the build's order, for a tree.
func pairShadows(target preflight.CopySwapTarget, built BuiltShadow) []copier.Shadow {
	if !target.Tree() {
		return []copier.Shadow{built}
	}
	var shadows []copier.Shadow
	for _, leaf := range built.Leaves() {
		shadows = append(shadows, leaf)
	}
	return shadows
}

// splitOutcomes places the recopy passes' outcomes where Reconciled
// reports them: a plain table's one pass as Outcome, a tree's passes, one
// per leaf, as Leaves.
func (r *Reconciler) splitOutcomes(outcomes []checksum.Outcome) (checksum.Outcome, []checksum.Outcome) {
	if r.target.Tree() {
		return checksum.Outcome{}, outcomes
	}
	return outcomes[0], nil
}

// frontiers lists, pair by pair, the watermark the row records: the
// table's own for a plain table, each leaf's own for a tree, whose row
// keeps no table-wide one. A tree row whose progress does not list the
// leaves in order is refused (checkLeafProgress).
func (r *Reconciler) frontiers(cp checkpoint.Checkpoint) ([]copier.Watermark, error) {
	if !r.target.Tree() {
		return []copier.Watermark{cp.Watermark}, nil
	}
	if err := checkLeafProgress(cp, r.shadow.Leaves()); err != nil {
		return nil, err
	}
	frontiers := make([]copier.Watermark, len(cp.PartitionProgress))
	for i, leaf := range cp.PartitionProgress {
		frontiers[i] = leaf.Watermark
	}
	return frontiers, nil
}

// clearAbove clears every pair's shadow above its frontier, skipping a
// pair with nothing landed: with no watermark there is no pass, so no row
// above one to collide with, and whatever the earlier run committed is the
// resumed copier's to clear.
func (r *Reconciler) clearAbove(ctx context.Context, pool *pgxpool.Pool, frontiers []copier.Watermark) error {
	for i, pair := range r.pairs {
		if !frontiers[i].Valid() {
			continue
		}
		// INV: CO-4 — every shadow row the pass does not compare is
		// removed before the pass, so none can hold a value a recopy puts
		// back.
		if err := copier.ClearAbove(ctx, pool, r.target, pair.shadow, r.lock, frontiers[i], r.clearOpts); err != nil {
			return err
		}
	}
	return nil
}

// recopy runs one recopy pass per pair through its frontier, and none for
// a pair with nothing landed, returning each pass's outcome in pair order.
func (r *Reconciler) recopy(ctx context.Context, pool *pgxpool.Pool, frontiers []copier.Watermark) ([]checksum.Outcome, error) {
	outcomes := make([]checksum.Outcome, len(r.pairs))
	for i, pair := range r.pairs {
		if !frontiers[i].Valid() {
			continue
		}
		// INV: CO-3 — the policy is stated: reconcile mode recopies.
		outcome, err := pair.verifier.Check(ctx, pool, frontiers[i], checksum.DivergenceRecopy)
		if err != nil {
			return nil, err
		}
		outcomes[i] = outcome
	}
	return outcomes, nil
}

// resumedProgress is a row's partition progress after a reconcile: for a
// tree, every leaf keeps its frontier, and no leaf stays verified, since
// the recopy may have changed any leaf's shadow and the run verifies every
// leaf again past the copy; a plain table's row has none and keeps none.
func resumedProgress(progress []checkpoint.PartitionProgress) []checkpoint.PartitionProgress {
	resumed := append([]checkpoint.PartitionProgress(nil), progress...)
	for i := range resumed {
		resumed[i].Verified = false
	}
	return resumed
}

// copyComplete reports whether the row's copy has landed every key: the
// table's watermark is complete, or for a tree, every leaf's is.
func copyComplete(cp checkpoint.Checkpoint) bool {
	if len(cp.PartitionProgress) == 0 {
		return cp.Watermark.Complete()
	}
	for _, leaf := range cp.PartitionProgress {
		if !leaf.Watermark.Complete() {
			return false
		}
	}
	return true
}

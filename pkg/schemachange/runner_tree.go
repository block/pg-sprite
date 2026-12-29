package schemachange

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// buildShadow builds the shadow the target's proof calls for: a shadow
// tree for the root of a partition tree, a shadow table otherwise.
func (r *Runner) buildShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement) (BuiltShadow, error) {
	if target.Tree() {
		return BuildShadowTree(ctx, pool, lock, target, st, r.opts.Shadow)
	}
	return BuildShadow(ctx, pool, lock, target, st, r.opts.Shadow)
}

// inspectShadow re-derives the shadow a stopped run left, as the target's
// proof calls for: a shadow tree for the root of a partition tree, a
// shadow table otherwise.
func (r *Runner) inspectShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement) (BuiltShadow, error) {
	if target.Tree() {
		return InspectShadowTree(ctx, pool, lock, target, st, r.opts.Shadow)
	}
	return InspectShadow(ctx, pool, lock, target, st, r.opts.Shadow)
}

// leafProgress is the partition progress a fresh run on built starts
// from: one entry per leaf, in the order the build lists them, with
// nothing landed and nothing verified; none for a shadow table.
func leafProgress(built BuiltShadow) []checkpoint.PartitionProgress {
	var progress []checkpoint.PartitionProgress
	for _, leaf := range built.Leaves() {
		progress = append(progress, checkpoint.PartitionProgress{Partition: leaf.SourceTable()})
	}
	return progress
}

// proveQuiescedTree fills and gates the shadow tree of a quiesced run,
// one leaf pair at a time (P3, P7): every leaf is copied from its own
// frontier in the row's partition progress, then every leaf pair is
// verified and marked so, and the tree gate is handed one proof per leaf.
// The row's table-wide watermark stays the zero value throughout (P6).
// Leaf i's progress is the row's entry i (checkLeafProgress). A resumed
// row continues each leaf's copy from its frontier, and every leaf is
// verified again, since a leaf's proof lives in memory only and the gate
// needs one for each.
// The returned report sums the leaves' passes.
func (r *Runner) proveQuiescedTree(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) (CutoverReady, checksum.Report, error) {
	if err := checkLeafProgress(state.cp, state.built.Leaves()); err != nil {
		return CutoverReady{}, checksum.Report{}, err
	}
	if state.cp.Phase == checkpoint.PhaseCopying {
		r.startPhase(progress.OperationCopy)
		fill := leafFill{opts: r.copierOptions(), next: checkpoint.PhaseVerifying}
		if err := r.copyLeaves(ctx, pool, lock, target, state, fill); err != nil {
			return CutoverReady{}, checksum.Report{}, err
		}
	}
	verified, report, err := r.verifyLeaves(ctx, lock, target, state, func(through copier.Watermark, _ int) verifyPass {
		return func(ctx context.Context, verifier *checksum.Verifier) (checksum.Outcome, error) {
			// INV: CO-3 — as for a plain table: a quiesced leaf has no
			// writer to explain a difference, so a difference stops it.
			return verifier.Check(ctx, pool, through, checksum.DivergenceAbort)
		}
	})
	if err != nil {
		return CutoverReady{}, report, err
	}
	ready, err := GateCutoverTree(ctx, pool, lock, state.built, verified, r.opts.Shadow)
	return ready, report, err
}

// checkLeafProgress refuses a row whose partition progress does not list
// the shadow tree's leaves, one entry each, in the build's order: the run
// reads each leaf's frontier and verdict by its position, and a resumed
// row was written by an earlier run over the tree the proof records.
func checkLeafProgress(cp checkpoint.Checkpoint, leaves []LeafShadow) error {
	if len(cp.PartitionProgress) != len(leaves) {
		// INV: ST-2
		return fmt.Errorf("%w (ST-2): checkpoint row for %s.%s records %d partitions' progress for a shadow tree of %d leaves", ErrInvariantViolation, cp.Schema, cp.Table, len(cp.PartitionProgress), len(leaves))
	}
	for i, leaf := range leaves {
		if cp.PartitionProgress[i].Partition != leaf.SourceTable() {
			// INV: ST-2
			return fmt.Errorf("%w (ST-2): checkpoint row for %s.%s records partition %s where the shadow tree has leaf %s", ErrInvariantViolation, cp.Schema, cp.Table, cp.PartitionProgress[i].Partition, leaf.SourceTable())
		}
	}
	return nil
}

// leafFill is how a run copies its leaves: the copier options, paced in a
// live run; in a live run, the applied position the saves record and the
// positions the catch-up reads, which follow the copy from leaf to leaf;
// and the phase the row moves to once the last leaf is complete.
type leafFill struct {
	opts      copier.Options
	applied   appliedSource
	positions *leafPositions
	next      checkpoint.Phase
}

// copyLeaves copies every leaf pair in turn, each from its frontier to the
// end of its key space, saving the frontier as a plain table's copy saves
// its watermark, and leaves the row in fill.next once the last leaf is
// complete. A leaf already complete returns at once.
func (r *Runner) copyLeaves(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState, fill leafFill) error {
	leaves := state.built.Leaves()
	for i, leaf := range leaves {
		frontier := &state.cp.PartitionProgress[i].Watermark
		c, err := copier.NewCopier(target, leaf, lock, *frontier, fill.opts)
		if err != nil {
			return copyRefusal(err, state.cp.Schema, state.cp.Table)
		}
		next := checkpoint.PhaseCopying
		if i == len(leaves)-1 {
			next = fill.next
		}
		fill.positions.start(i, c)
		err = r.runCopy(ctx, pool, lock, copyRun{copier: c, frontier: frontier, applied: fill.applied}, state, next)
		fill.positions.finish(i)
		if err != nil {
			return err
		}
	}
	return nil
}

// leafPass is the verification pass for one leaf pair, through the
// frontier its copy landed, given how many keys the passes before it have
// left for the swap to compare.
type leafPass func(through copier.Watermark, carried int) verifyPass

// verifyLeaves runs one verification pass per leaf pair, saving the row
// with the leaf marked verified after each, and returns every leaf's proof
// with the sum of their reports.
func (r *Runner) verifyLeaves(ctx context.Context, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState, pass leafPass) ([]checksum.VerifiedShadow, checksum.Report, error) {
	leaves := state.built.Leaves()
	var total checksum.Report
	carried := 0
	verified := make([]checksum.VerifiedShadow, 0, len(leaves))
	for i, leaf := range leaves {
		through := state.cp.PartitionProgress[i].Watermark
		proof, report, err := r.verifyWith(ctx, lock, target, verifyScope{shadow: leaf, through: through}, pass(through, carried))
		total = addLeafReport(total, report)
		if err != nil {
			return nil, total, err
		}
		carried += len(proof.Carried())
		verified = append(verified, proof)
		state.cp.PartitionProgress[i].Verified = true
		if err := r.save(ctx, lock, state, checkpoint.PhaseVerifying); err != nil {
			return nil, total, err
		}
	}
	return verified, total, nil
}

// addLeafReport adds one leaf pair's pass to the tree's report: chunks,
// rows, mismatches, and a live pass's settled, unsettled, and carried
// counts add up, and the frontier is the leaf's, which is the complete
// watermark for every leaf a pass reaches.
func addLeafReport(total, leaf checksum.Report) checksum.Report {
	total.Through = leaf.Through
	total.Chunks += leaf.Chunks
	total.Rows += leaf.Rows
	total.Mismatches = append(total.Mismatches, leaf.Mismatches...)
	total.Settled += leaf.Settled
	total.Unsettled += leaf.Unsettled
	total.Carried += leaf.Carried
	return total
}

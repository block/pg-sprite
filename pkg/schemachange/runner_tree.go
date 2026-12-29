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
		if err := r.copyLeaves(ctx, pool, lock, target, state); err != nil {
			return CutoverReady{}, checksum.Report{}, err
		}
	}
	verified, report, err := r.verifyLeaves(ctx, pool, lock, target, state)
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

// copyLeaves copies every leaf pair in turn, each from its frontier to the
// end of its key space, saving the frontier as a plain table's copy saves
// its watermark, and leaves the row in PhaseVerifying once the last leaf
// is complete.
func (r *Runner) copyLeaves(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) error {
	leaves := state.built.Leaves()
	r.startPhase(progress.OperationCopy)
	for i, leaf := range leaves {
		frontier := &state.cp.PartitionProgress[i].Watermark
		c, err := copier.NewCopier(target, leaf, lock, *frontier, r.copierOptions())
		if err != nil {
			return copyRefusal(err, state.cp.Schema, state.cp.Table)
		}
		next := checkpoint.PhaseCopying
		if i == len(leaves)-1 {
			next = checkpoint.PhaseVerifying
		}
		if err := r.runCopy(ctx, pool, lock, copyRun{copier: c, frontier: frontier}, state, next); err != nil {
			return err
		}
	}
	return nil
}

// verifyLeaves runs one verification pass per leaf pair, under
// DivergenceAbort, saving the row with the leaf marked verified after
// each, and returns every leaf's proof with the sum of their reports.
func (r *Runner) verifyLeaves(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) ([]checksum.VerifiedShadow, checksum.Report, error) {
	leaves := state.built.Leaves()
	var total checksum.Report
	verified := make([]checksum.VerifiedShadow, 0, len(leaves))
	for i, leaf := range leaves {
		through := state.cp.PartitionProgress[i].Watermark
		proof, report, err := r.verifyWith(ctx, lock, target, verifyScope{shadow: leaf, through: through}, func(ctx context.Context, verifier *checksum.Verifier) (checksum.Outcome, error) {
			// INV: CO-3 — as for a plain table: a quiesced leaf has no
			// writer to explain a difference, so a difference stops it.
			return verifier.Check(ctx, pool, through, checksum.DivergenceAbort)
		})
		total = addLeafReport(total, report)
		if err != nil {
			return nil, total, err
		}
		verified = append(verified, proof)
		state.cp.PartitionProgress[i].Verified = true
		if err := r.save(ctx, lock, state, checkpoint.PhaseVerifying); err != nil {
			return nil, total, err
		}
	}
	return verified, total, nil
}

// addLeafReport adds one leaf pair's pass to the tree's report: chunks,
// rows, and mismatches add up, and the frontier is the leaf's, which is
// the complete watermark for every leaf a pass reaches.
func addLeafReport(total, leaf checksum.Report) checksum.Report {
	total.Through = leaf.Through
	total.Chunks += leaf.Chunks
	total.Rows += leaf.Rows
	total.Mismatches = append(total.Mismatches, leaf.Mismatches...)
	return total
}

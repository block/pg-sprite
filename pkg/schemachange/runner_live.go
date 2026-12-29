package schemachange

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
)

// swapLive fills and swaps the shadow of a live run, with the source
// taking writes throughout. The row's slot is made decodable from, the
// stream on it is opened at the row's position and applied to the shadow
// by a capture that runs beside the fill — the copy, when the row is
// still in it, then catching up to a marker past every change committed
// so far, then the live verification pass — the cutover gate, and the
// wait for no reader or writer to hold the table (awaitCutoverLocks). The
// capture is ended before the swap, so the swap's drain is the only
// stream on the slot, and the row records the position the capture
// confirmed through, which is where the drain reopens the stream under
// the swap's lock (ST-4).
//
// A row the run stopped in PhaseCutover whose swap the catalog shows
// rolled back is a run back before its cutover: the row is written back
// to PhaseCatchingUp first, since the resume inspection and the
// reconcile read a cutover row as a swap whose outcome is still unknown
// (LK-4), and the run then catches up and verifies again from the row's
// position.
func (r *Runner) swapLive(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) (checksum.Report, error) {
	if state.cp.Phase == checkpoint.PhaseCutover {
		if err := r.save(ctx, lock, state, checkpoint.PhaseCatchingUp); err != nil {
			return checksum.Report{}, err
		}
	}
	if err := r.liveReady(ctx, pool, lock, target, state); err != nil {
		return checksum.Report{}, err
	}
	from := state.cp.LastAppliedLSN
	if from == 0 {
		// INV: ST-4 — a live row always carries the position its stream
		// resumes from; a row without one was not written by this run.
		return checksum.Report{}, fmt.Errorf("%w (ST-4): checkpoint row for %s.%s names slot %s but no position to resume its stream from", ErrInvariantViolation, state.cp.Schema, state.cp.Table, state.cp.SlotName)
	}
	flusher, err := applier.NewFlusher(target, state.built, lock, r.opts.Applier)
	if err != nil {
		return checksum.Report{}, err
	}
	fill, err := r.newLiveFill(target, lock, state)
	if err != nil {
		return checksum.Report{}, err
	}
	cap, liveCtx, err := r.startCapture(ctx, pool, target, flusher, fill, from)
	if err != nil {
		return checksum.Report{}, err
	}
	fill.lag.follow(r.paceSource(cap.catchup))
	ready, report, fillErr := r.fillLive(liveCtx, pool, lock, target, state, fill, cap)
	endErr := cap.end(ctx, pool, r.opts.sleep())
	if err := captureOutcome(ctx, cap, fillErr, endErr); err != nil {
		return report, recordCopyPaced(err, state.copyPaced)
	}
	// INV: ST-4 — the position the drain reopens from is the one the
	// capture confirmed: everything below it is in the shadow.
	state.cp.LastAppliedLSN = max(from, cap.catchup.Confirmed())
	// INV: LK-4 — the row says cutover before the swap is attempted.
	if err := r.save(ctx, lock, state, checkpoint.PhaseCutover); err != nil {
		return report, err
	}
	landed, err := landedThrough(state.cp)
	if err != nil {
		return report, err
	}
	drain := r.drain(target, state.built, flusher, landed, state.cp.LastAppliedLSN)
	swapped, err := Cutover(ctx, pool, lock, ready, drain, r.cutoverOptions())
	if err != nil {
		return report, err
	}
	state.swappedTable = swapped
	state.swapped = true
	return report, nil
}

// liveFill is what a live run fills the shadow with while its capture
// runs: the copier, when the row is still copying, and in either case the
// position source the catch-up reads for the keys it may write (CO-4) and
// the lag the copier is paced by, which reads the capture once the capture
// has started. A tree's fill has no one copier or position: leaves follows
// the copy of each leaf in turn (copyLeaves).
type liveFill struct {
	copier    *copier.Copier
	positions applier.PositionSource
	leaves    *leafPositions
	lag       *streamLag
}

// newLiveFill makes the fill for the row's phase. A row past the copy
// carries the complete watermark, so every key is landed and the catch-up
// may write any of them; a row still copying carries the watermark the
// copier resumes from, and the copier's own position is what landed.
func (r *Runner) newLiveFill(target preflight.CopySwapTarget, lock *dbconn.TableLockSession, state *runState) (liveFill, error) {
	lag := &streamLag{}
	if target.Tree() {
		return newLiveTreeFill(state, lag)
	}
	if state.cp.Phase == checkpoint.PhaseCopying {
		c, err := copier.NewCopier(target, state.built, lock, state.cp.Watermark, r.pacedCopier(lag))
		if err != nil {
			return liveFill{}, copyRefusal(err, state.cp.Schema, state.cp.Table)
		}
		return liveFill{copier: c, positions: c, lag: lag}, nil
	}
	if !state.cp.Watermark.Complete() {
		// INV: CO-4
		return liveFill{}, fmt.Errorf("%w (CO-4): checkpoint row for %s.%s is in phase %s with a watermark short of the key space", ErrInvariantViolation, state.cp.Schema, state.cp.Table, state.cp.Phase)
	}
	return liveFill{positions: landedPosition{watermark: state.cp.Watermark}, lag: lag}, nil
}

// landedPosition is the position source of a run whose copy has landed
// every key: the complete watermark, cut and landed alike, with nothing in
// flight.
type landedPosition struct {
	watermark copier.Watermark
}

// Position implements applier.PositionSource.
func (p landedPosition) Position() copier.Position {
	return copier.Position{Watermark: p.watermark, Cut: p.watermark}
}

// fillLive carries the row from its phase to the cutover gate under the
// running capture: the copy, catching up to a marker, the live
// verification pass, the gate, and the wait outside the lock queue while a
// reader or writer holds the table. Every row before the gate catches up
// before the pass, whichever phase it resumed in. ctx is the capture's context, so a
// capture that fails ends the step in progress.
func (r *Runner) fillLive(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState, fill liveFill, cap *capture) (CutoverReady, checksum.Report, error) {
	if state.cp.Phase == checkpoint.PhaseCopying {
		if err := r.copyLive(ctx, pool, lock, target, state, fill, cap); err != nil {
			return CutoverReady{}, checksum.Report{}, err
		}
	}
	// A row resumed in PhaseVerifying catches up again before the pass:
	// the pass's settle wait bounds how far the stream lags a chunk's
	// read, not the backlog a stopped run left, and a pass that starts
	// behind it leaves every chunk unsettled.
	if state.cp.Phase == checkpoint.PhaseCatchingUp || state.cp.Phase == checkpoint.PhaseVerifying {
		if err := r.awaitCaughtUp(ctx, pool, lock, state, cap); err != nil {
			return CutoverReady{}, checksum.Report{}, err
		}
	}
	ready, report, err := r.verifyLive(ctx, pool, lock, target, state, cap)
	if err != nil {
		return CutoverReady{}, report, err
	}
	// The ANALYZE runs while the capture still applies the stream, so the
	// changes that arrive meanwhile stay off the drain the swap runs under
	// its lock.
	if err := r.analyzeShadowStatistics(ctx, pool, lock, state); err != nil {
		return CutoverReady{}, report, err
	}
	// INV: LK-2 — the swap is started only once no reader or writer holds
	// the table, and the wait for one runs here, under the capture.
	if err := r.awaitCutoverLocks(ctx, pool, state.built); err != nil {
		return CutoverReady{}, report, err
	}
	return ready, report, nil
}

// copyLive runs a live run's copy under its capture: the table's copier,
// or every leaf of a tree in turn with the catch-up reading the leaf being
// copied from its copier. Either leaves the row in PhaseCatchingUp.
func (r *Runner) copyLive(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState, fill liveFill, cap *capture) error {
	r.startPhase(progress.OperationCopy)
	if target.Tree() {
		return r.copyLeaves(ctx, pool, lock, target, state, leafFill{
			opts: r.pacedCopier(fill.lag), applied: cap.catchup.Confirmed, positions: fill.leaves, next: checkpoint.PhaseCatchingUp,
		})
	}
	return r.runCopy(ctx, pool, lock, copyRun{copier: fill.copier, frontier: &state.cp.Watermark, applied: cap.catchup.Confirmed}, state, checkpoint.PhaseCatchingUp)
}

// verifyLive runs a live run's verification and gate: one live pass over
// the table, or one per leaf pair of a tree, and the gate of its kind.
func (r *Runner) verifyLive(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState, cap *capture) (CutoverReady, checksum.Report, error) {
	if target.Tree() {
		verified, report, err := r.verifyLeaves(ctx, lock, target, state, func(through copier.Watermark, carried int) verifyPass {
			return r.livePass(pool, cap, through, carried)
		})
		if err != nil {
			return CutoverReady{}, report, err
		}
		ready, err := GateCutoverTree(ctx, pool, lock, state.built, verified, r.opts.Shadow)
		return ready, report, err
	}
	verified, report, err := r.verifyWith(ctx, lock, target, verifyScope{shadow: state.built, through: state.cp.Watermark}, r.livePass(pool, cap, state.cp.Watermark, 0))
	if err != nil {
		return CutoverReady{}, report, err
	}
	ready, err := GateCutover(ctx, pool, lock, state.built, verified, r.opts.Shadow)
	return ready, report, err
}

// livePass is one live verification pass through the frontier through,
// with the capture's catch-up as its confirmed source, allowed to leave
// for the swap what the passes before it, which left carried keys, have
// not used of the run's carry budget.
func (r *Runner) livePass(pool *pgxpool.Pool, cap *capture, through copier.Watermark, carried int) verifyPass {
	return func(ctx context.Context, verifier *checksum.Verifier) (checksum.Outcome, error) {
		live := r.opts.Live
		live.Confirmed = r.liveConfirmed(cap.catchup)
		// INV: CO-1 — a key still changing when its chunk runs out of
		// rereads is left for the run's swap, which compares it where it
		// cannot change; the cap bounds what that reads under the lock,
		// across every leaf of a tree, as the tree gate counts them.
		live.CarryKeys = carryAllowance(live.CarryKeys, carried)
		// INV: CO-3 — the policy is stated: a difference the stream
		// cannot explain within the settle wait stops the run, since the
		// stream is the shadow's only other writer.
		return verifier.CheckLive(ctx, pool, through, checksum.DivergenceAbort, live)
	}
}

// carryAllowance is how many keys one live pass may leave for the swap:
// what is left of the run's budget once earlier passes over a tree's other
// leaves left carried keys. The budget is the configured count, or
// checksum.MaxCarryKeys when none is configured; an allowance of zero
// leaves no key.
func carryAllowance(configured, carried int) int {
	budget := configured
	if budget == 0 {
		budget = checksum.MaxCarryKeys
	}
	return max(budget-carried, 0)
}

// liveConfirmed is the catch-up a live run's verification pass reads its
// confirmed position from: the run's own, wrapped when the Runner has a
// wrap set.
func (r *Runner) liveConfirmed(c *applier.Catchup) checksum.ConfirmedSource {
	if r.liveWrap == nil {
		return c
	}
	return r.liveWrap(c)
}

// awaitCaughtUp waits until the capture has confirmed past a marker
// written to the WAL now — every change committed before the wait began
// is then in the shadow — and leaves the row in PhaseVerifying at the
// confirmed position. The wait is bounded by ctx alone: a source written
// faster than the capture applies is a run that has not caught up, and
// the capture's own lag ceiling is what ends it. A wait that ctx ends is
// reported as a *CatchupWaitError carrying the catch-up's status at that
// moment, so the caller reads what the capture was waiting on.
func (r *Runner) awaitCaughtUp(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, state *runState, cap *capture) error {
	r.startPhase(progress.OperationCatchUp)
	stopReporting := r.reportCatchup(cap.catchup)
	defer stopReporting()
	marker, err := markWAL(ctx, pool)
	if err != nil {
		return err
	}
	sleep := r.opts.sleep()
	for cap.catchup.Confirmed() < marker {
		if err := sleep(ctx, r.opts.livePoll()); err != nil {
			return &CatchupWaitError{Schema: state.cp.Schema, Table: state.cp.Table, Marker: marker, Status: cap.catchup.Status(), Err: err}
		}
	}
	state.cp.LastAppliedLSN = max(state.cp.LastAppliedLSN, cap.catchup.Confirmed())
	return r.save(ctx, lock, state, checkpoint.PhaseVerifying)
}

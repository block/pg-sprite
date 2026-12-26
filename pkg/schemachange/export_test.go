package schemachange

import (
	"context"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// This file exposes test-only hooks to the package's external tests; it
// compiles only with them, so nothing here is importable API.

// overMarkStatus reads a catch-up's status with the stream's lag put one
// byte over the copy's pace mark for its first readings, and as the
// catch-up has it after them. onOver, when set, is called at each reading
// over the mark, which is a worker about to be held before its chunk.
type overMarkStatus struct {
	source catchupStatus
	mark   uint64
	left   atomic.Int64
	onOver func()
}

func (s *overMarkStatus) Status() applier.Status {
	status := s.source.Status()
	if s.left.Add(-1) < 0 {
		return status
	}
	status.WALEnd = status.Confirmed + decode.LSN(s.mark) + 1
	if s.onOver != nil {
		s.onOver()
	}
	return status
}

// PaceOverMark makes r's live runs read the stream's lag as over the copy's
// pace mark for the first readings of it, calling onOver at each, and as
// the run's catch-up has it after them. It lets a test drive the copy's
// pace through a whole Run without depending on the stream's lag crossing
// the mark on its own.
func PaceOverMark(r *Runner, readings int64, onOver func()) {
	mark := copyPaceMark(r.opts.slotLagCeiling())
	r.paceWrap = func(c catchupStatus) catchupStatus {
		s := &overMarkStatus{source: c, mark: mark, onOver: onOver}
		s.left.Store(readings)
		return s
	}
}

// WrapLiveConfirmed makes r's live verification pass read its confirmed
// position from what wrap returns for the run's catch-up. wrap is called
// once per pass, just before the pass begins, so it can also hold the
// catch-up's flushes with Pause and decide, at every read of the
// position the pass makes before a reread, what the shadow holds when
// the reread reads it.
func WrapLiveConfirmed(r *Runner, wrap func(*applier.Catchup) checksum.ConfirmedSource) {
	r.liveWrap = wrap
}

// AfterDiscardProof makes r's DiscardByName call hook between each proof
// of the table and the discard that takes its lock, so a test can drop or
// make the table in the window a caller's timing alone would open.
func AfterDiscardProof(r *Runner, hook func()) {
	r.afterDiscardProof = hook
}

// JoinDiscardRelease is the fold Runner.Discard makes of its table lock's
// release error into its own outcome, so a test can drive a release
// failure that a live lock session cannot be made to produce on demand.
func JoinDiscardRelease(discardErr error, schema, table string, releaseErr error) error {
	return joinDiscardRelease(discardErr, schema, table, releaseErr)
}

// DiscardOrphanSlot runs the step of Runner.Discard that drops a slot no
// row records, so a test reaches the checks it makes under the slot's
// lock, which the up-front refusal otherwise answers first.
func DiscardOrphanSlot(ctx context.Context, r *Runner, pool *pgxpool.Pool, shape preflight.CopySwapShape) error {
	return r.discardOrphanSlot(ctx, shape, func(ctx context.Context) error {
		return decode.DropIdleSlot(ctx, r.cfg, pool, shape.DecodingName())
	})
}

// SwapOnce runs one swap transaction of Cutover with no drain, without the
// wait outside the lock queue before it or the retry and outcome read
// after it, so a test can stop the transaction itself and see how it ends.
func SwapOnce(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, ready CutoverReady) error {
	_, _, err := swapOnce(ctx, pool, lock, ready, nil, CutoverOptions{})
	return err
}

// MarkDrainWAL is the drain's WAL marker, in a transaction of its own on
// pool, so a test can stop it between its BEGIN and its marker.
func MarkDrainWAL(ctx context.Context, pool *pgxpool.Pool) (decode.LSN, error) {
	return markWAL(ctx, pool)
}

// DropWriteFenceFromOld is the step of a run kept through KeepOld that
// takes the write fence off the retained source.
func DropWriteFenceFromOld(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, swapped SwappedTable) error {
	return dropWriteFenceFromOld(ctx, pool, lock, swapped, Options{})
}

// DropRecordedShadow is the step of Runner.DiscardGone that drops the
// shadow the row's proof records.
func DropRecordedShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, proof Proof) error {
	return dropRecordedShadow(ctx, pool, lock, proof, Options{})
}

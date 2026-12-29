package schemachange

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// errCaptureEnded is the cause a capture's context ends with when its
// owner stops it: the one end of a catch-up that is not a failure.
var errCaptureEnded = errors.New("capture ended by the run")

// errCaptureEndWaitExpired is what a capture's end returns when its own
// bound on closing the stream and waiting for the slot ran out. It is not
// a context error: the caller's context did not end, so the stop the
// capture ended beside keeps its own code.
var errCaptureEndWaitExpired = errors.New("capture end wait expired")

// slotIdlePoll is how often a run that has stopped its stream reads the
// slot while it waits for the stream's backend to let the slot go.
const slotIdlePoll = 50 * time.Millisecond

// capture is a live run's change capture: the stream on the row's slot and
// the catch-up applying it to the shadow, running on their own goroutine
// from startCapture until end. The run reads the catch-up's confirmed
// position while the capture runs; nothing else of it is shared.
type capture struct {
	stream  *decode.Stream
	catchup *applier.Catchup
	cancel  context.CancelCauseFunc
	wg      sync.WaitGroup
	// err is what the catch-up's Run returned; it is read after wg has
	// been waited for, or through failure.
	err error
}

// startCapture opens the stream at from and starts the catch-up applying
// it through flusher, reading the fill's positions for the keys it may
// write (CO-4): one table's, or for a tree every leaf's, each change
// judged against the leaf it was written to.
// It returns the capture and the context the rest of the fill runs under:
// a catch-up that fails cancels it with its error as the cause, so the
// copy or the pass in progress stops instead of filling a shadow the
// stream has stopped keeping current.
func (r *Runner) startCapture(ctx context.Context, pool *pgxpool.Pool, target preflight.CopySwapTarget, flusher *applier.Flusher, fill liveFill, from decode.LSN) (*capture, context.Context, error) {
	stream, err := decode.OpenStream(ctx, r.cfg, pool, target, from)
	if err != nil {
		return nil, nil, err
	}
	catchup, err := r.newCatchup(stream, flusher, fill)
	if err != nil {
		return nil, nil, errors.Join(err, closeStream(ctx, stream))
	}
	liveCtx, cancel := context.WithCancelCause(ctx)
	c := &capture{stream: stream, catchup: catchup, cancel: cancel}
	c.wg.Go(func() {
		c.err = catchup.Run(liveCtx, pool)
		cancel(c.err)
	})
	return c, liveCtx, nil
}

// newCatchup is the catch-up for the fill: a tree's judges each change
// against its leaf's position, a table's against the one position.
func (r *Runner) newCatchup(stream *decode.Stream, flusher *applier.Flusher, fill liveFill) (*applier.Catchup, error) {
	if fill.leaves != nil {
		return applier.NewTreeCatchup(stream, flusher, fill.leaves, r.opts.Catchup)
	}
	return applier.NewCatchup(stream, flusher, fill.positions, r.opts.Catchup)
}

// end stops the capture and waits for its goroutine, closes the stream,
// and waits for the slot to be let go by the stream's backend, so the
// next stream on the slot — the swap's drain — opens on a slot nobody
// holds. The stop and the wait outlive the caller's context, since a
// cancelled run has to end its capture too, but are bounded so they
// return against a server that has stopped answering.
func (c *capture) end(ctx context.Context, pool *pgxpool.Pool, sleep func(context.Context, time.Duration) error) error {
	c.cancel(errCaptureEnded)
	c.wg.Wait()
	endCtx, cancel := context.WithTimeoutCause(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout, errCaptureEndWaitExpired)
	defer cancel()
	if err := closeStream(endCtx, c.stream); err != nil {
		return endWaitError(endCtx, err)
	}
	return endWaitError(endCtx, awaitSlotIdle(endCtx, pool, c.stream.Slot(), sleep))
}

// endWaitError reports an error out of a capture's end. When the end's own
// bound expired, the error is errCaptureEndWaitExpired with the text of
// what was waiting, and no longer matches context.DeadlineExceeded, so a
// run's verdict does not read the expiry as the caller's cancellation.
func endWaitError(endCtx context.Context, err error) error {
	if err == nil || !errors.Is(context.Cause(endCtx), errCaptureEndWaitExpired) {
		return err
	}
	return fmt.Errorf("%w after %s: %s", errCaptureEndWaitExpired, dbconn.DefaultConnectTimeout, err.Error())
}

// failure is the catch-up's error when it is the catch-up's own: anything
// but the clean stop its owner asked for. A stop that carried a failure
// sentinel out of the cycle it interrupted is the failure, not the stop.
func (c *capture) failure() error {
	if errors.Is(c.err, errCaptureEnded) && !captureFailed(c.err) {
		return nil
	}
	return c.err
}

// captureFailed reports whether a catch-up's error carries a failure of
// the capture's own, as distinct from the stop that ended it.
func captureFailed(err error) bool {
	sentinels := []error{
		applier.ErrInvariantViolation,
		applier.ErrTableLockLost,
		applier.ErrBatchDeferred,
		applier.ErrBatchDeadlocked,
		decode.ErrStreamEnded,
		decode.ErrSlotLost,
		decode.ErrSlotLagCeiling,
		decode.ErrSlotLagUnknown,
		decode.ErrUnsupportedChange,
		decode.ErrSourceShapeChanged,
		decode.ErrSourceTreeChanged,
	}
	for _, sentinel := range sentinels {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	var lost *decode.SlotLostError
	var lag *decode.SlotLagExceededError
	return errors.As(err, &lost) || errors.As(err, &lag)
}

// captureOutcome folds what the fill and the capture's end returned into
// one error, with the catch-up's failure first when it has one: the fill
// then stopped on the capture's cancellation, which is not a failure of
// its own and is not reported as one. That holds only while the run's own
// context, ctx, is still live — when ctx ended, the capture stopped on
// the same stop the fill did, and what the fill was doing when it stopped
// is what the run reports.
func captureOutcome(ctx context.Context, c *capture, fillErr, endErr error) error {
	failure := c.failure()
	if failure != nil && ctx.Err() == nil && errors.Is(fillErr, context.Canceled) {
		fillErr = nil
	}
	return errors.Join(failure, fillErr, endErr)
}

// closeStream closes a stream's replication connection.
func closeStream(ctx context.Context, stream *decode.Stream) error {
	if err := stream.Close(ctx); err != nil {
		return fmt.Errorf("close stream on slot %s: %w", stream.Slot(), err)
	}
	return nil
}

// awaitSlotIdle waits until no backend holds the slot, or ctx ends,
// reading the slot on db. The backend that served a closed stream leaves
// on its own once it notices the connection gone; until it has, the slot
// is active and no stream can open on it.
func awaitSlotIdle(ctx context.Context, db dbconn.RowQuerier, name string, sleep func(context.Context, time.Duration) error) error {
	for {
		status, found, err := decode.InspectSlot(ctx, db, name)
		if err != nil {
			return fmt.Errorf("await slot %s idle: %w", name, err)
		}
		if !found || !status.Active {
			return nil
		}
		if err := sleep(ctx, slotIdlePoll); err != nil {
			return fmt.Errorf("await slot %s idle, held by backend %d: %w", name, status.ActivePID, err)
		}
	}
}

package loadproof_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The host cancels mid-copy only on a periodic save of a copy still
// running: the fresh row has landed nothing, the copy's last save carries
// the complete watermark, and a save in another phase is past the copy.
func TestMidCopySaveIsOnlyAPartialCopyingWatermark(t *testing.T) {
	cases := map[string]struct {
		cp   checkpoint.Checkpoint
		want bool
	}{
		"fresh row, nothing landed": {checkpoint.Checkpoint{Phase: checkpoint.PhaseCopying}, false},
		"partial watermark":         {checkpoint.Checkpoint{Phase: checkpoint.PhaseCopying, Watermark: copier.NewWatermark(2002)}, true},
		"complete watermark":        {checkpoint.Checkpoint{Phase: checkpoint.PhaseCopying, Watermark: copier.NewWatermark(math.MaxInt64)}, false},
		"catching up":               {checkpoint.Checkpoint{Phase: checkpoint.PhaseCatchingUp, Watermark: copier.NewWatermark(5)}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, midCopySave(tc.cp))
		})
	}
}

// The host cancels mid-verify only once the running checksum step has
// compared a chunk, so the cancel lands inside the pass.
func TestMidVerifyNeedsAComparedChunkInTheChecksumStep(t *testing.T) {
	running := func(op progress.Operation, work *progress.Work) progress.Snapshot {
		return progress.Snapshot{Phase: progress.PhaseRunning, Detail: progress.Detail{Operation: op, Work: work}}
	}
	cases := map[string]struct {
		s    progress.Snapshot
		want bool
	}{
		"checksum with a chunk compared": {running(progress.OperationChecksum, &progress.Work{ChunksCompared: 1}), true},
		"checksum before any chunk":      {running(progress.OperationChecksum, &progress.Work{}), false},
		"checksum with no counters yet":  {running(progress.OperationChecksum, nil), false},
		"the copy":                       {running(progress.OperationCopy, &progress.Work{ChunksCompared: 1}), false},
		"a finished run": {progress.Snapshot{Phase: progress.PhaseFinished,
			Detail: progress.Detail{Operation: progress.OperationChecksum, Work: &progress.Work{ChunksCompared: 1}}}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, midVerify(tc.s))
		})
	}
}

// The host stops once mid-copy, then once mid-verify, before the call
// that runs to its verdict.
func TestHostStopsMidCopyThenMidVerify(t *testing.T) {
	assert.Equal(t, []stopPoint{stopMidCopy, stopMidVerify}, hostStops())
}

// A host resuming at once calls again only on the refusal of a held slot,
// read from the verdict's cause: another refusal, a failure, and a run
// that executed end its retries.
func TestSlotHeldRefusalIsOnlyTheResumeSlotHeldCause(t *testing.T) {
	cases := map[string]struct {
		v    verdict.Verdict
		want bool
	}{
		"refused, slot held": {verdict.Verdict{Outcome: verdict.OutcomeRefused,
			Cause: verdict.Cause(schemachange.CauseResumeSlotHeld)}, true},
		"refused, slot backlog": {verdict.Verdict{Outcome: verdict.OutcomeRefused,
			Cause: verdict.Cause(schemachange.CauseResumeSlotBacklog)}, false},
		"failed, slot held cause": {verdict.Verdict{Outcome: verdict.OutcomeFailed,
			Cause: verdict.Cause(schemachange.CauseResumeSlotHeld)}, false},
		"executed": {verdict.Verdict{Outcome: verdict.OutcomeExecutedViaCopyAndSwap}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, slotHeldRefusal(tc.v))
		})
	}
}

// A host resuming at once calls again only while the call is refused as
// resume-slot-held, checks every refusal before the next call, and stops
// at its deadline: two refusals then a run that executed count two; a
// refusal of another cause returns at once with none counted; a refusal
// its check rejects ends the retries with the check's error; and a slot
// held past the deadline ends them with errSlotStillHeld, every call
// counted.
func TestRetryWhileSlotHeldEndsOnTheFirstCallNotRefusedAsHeld(t *testing.T) {
	heldVerdict := verdict.Verdict{Outcome: verdict.OutcomeRefused, Cause: verdict.Cause(schemachange.CauseResumeSlotHeld)}
	backlog := verdict.Verdict{Outcome: verdict.OutcomeRefused, Cause: verdict.Cause(schemachange.CauseResumeSlotBacklog)}
	executed := verdict.Verdict{Outcome: verdict.OutcomeExecutedViaCopyAndSwap}
	// calls returns a call that gives the verdicts in order, the last one
	// for every call after them, and counts its calls in *n.
	calls := func(n *int, verdicts ...verdict.Verdict) func(context.Context) (attempt, error) {
		return func(context.Context) (attempt, error) {
			v := verdicts[min(*n, len(verdicts)-1)]
			*n++
			return attempt{verdict: v}, nil
		}
	}
	accept := func(context.Context) error { return nil }

	t.Run("refused twice, then executed", func(t *testing.T) {
		var n, checks int
		check := func(context.Context) error { checks++; return nil }
		a, held, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict, heldVerdict, executed), check, heldRetryBackoff, time.Minute)
		require.NoError(t, err)
		assert.Equal(t, executed, a.verdict)
		assert.Equal(t, 2, held.count)
		assert.Equal(t, 3, n)
		assert.Equal(t, 2, checks, "each refusal is checked before the next call")
		assert.Positive(t, held.waited, "the call that went through started after the backoffs")
	})

	t.Run("another refusal returns at once", func(t *testing.T) {
		var n int
		a, held, err := retryWhileSlotHeld(t.Context(), calls(&n, backlog), accept, heldRetryBackoff, time.Minute)
		require.NoError(t, err)
		assert.Equal(t, backlog, a.verdict)
		assert.Zero(t, held.count)
		assert.Equal(t, 1, n)
	})

	t.Run("a refusal the check rejects ends the retries", func(t *testing.T) {
		var n int
		rowChanged := errors.New("the refusal changed the checkpoint row")
		reject := func(context.Context) error { return rowChanged }
		_, held, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict, executed), reject, heldRetryBackoff, time.Minute)
		require.ErrorIs(t, err, rowChanged)
		assert.Equal(t, 1, held.count)
		assert.Equal(t, 1, n, "no call after the rejected refusal")
	})

	t.Run("a slot held past the deadline", func(t *testing.T) {
		var n int
		_, held, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict), accept, heldRetryBackoff, 300*time.Millisecond)
		require.ErrorIs(t, err, errSlotStillHeld)
		assert.Equal(t, n, held.count, "every call was refused and counted")
		assert.Greater(t, n, 1, "the host called again before the deadline")
	})

	// With no backoff and a deadline already past when the first call
	// returns, the host makes its first call and no other.
	t.Run("no call starts once the deadline has passed", func(t *testing.T) {
		noWait := func(int) time.Duration { return 0 }
		for range 64 {
			var n int
			_, held, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict), accept, noWait, 0)
			require.ErrorIs(t, err, errSlotStillHeld)
			require.Equal(t, 1, n, "a call started after the deadline")
			require.Equal(t, 1, held.count)
		}
	})

	// A backoff as long as the deadline wakes the wait at the deadline
	// itself, the instant a context's timer may not yet have recorded, so
	// the first refusal is the only call.
	t.Run("a backoff that reaches a positive deadline starts no call after it", func(t *testing.T) {
		const deadline = 20 * time.Millisecond
		toTheDeadline := func(int) time.Duration { return deadline }
		for range 16 {
			var n int
			_, held, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict), accept, toTheDeadline, deadline)
			require.ErrorIs(t, err, errSlotStillHeld)
			require.Equal(t, 1, n, "a call started at the deadline")
			require.Equal(t, 1, held.count)
		}
	})

	// The deadline ends the wait, not the backoff: an hour-long backoff
	// with a 20 ms deadline returns with the slot still held, long before
	// the hour.
	t.Run("the deadline cuts a longer backoff short", func(t *testing.T) {
		anHour := func(int) time.Duration { return time.Hour }
		var n int
		began := time.Now()
		_, _, err := retryWhileSlotHeld(t.Context(), calls(&n, heldVerdict), accept, anHour, 20*time.Millisecond)
		require.ErrorIs(t, err, errSlotStillHeld)
		assert.Less(t, time.Since(began), time.Minute, "the wait ran past the deadline")
		assert.Equal(t, 1, n)
	})
}

// The retry loop asks its backoff for the wait after the retry-th refusal,
// counting from 1, so the doubling heldRetryBackoff defines is the one the
// host waits.
func TestRetryWhileSlotHeldAsksTheBackoffForEachRetryInOrder(t *testing.T) {
	heldVerdict := verdict.Verdict{Outcome: verdict.OutcomeRefused, Cause: verdict.Cause(schemachange.CauseResumeSlotHeld)}
	executed := verdict.Verdict{Outcome: verdict.OutcomeExecutedViaCopyAndSwap}
	verdicts := []verdict.Verdict{heldVerdict, heldVerdict, heldVerdict, executed}
	var n int
	call := func(context.Context) (attempt, error) {
		v := verdicts[n]
		n++
		return attempt{verdict: v}, nil
	}
	var asked []int
	backoff := func(retry int) time.Duration {
		asked = append(asked, retry)
		return time.Millisecond
	}
	_, held, err := retryWhileSlotHeld(t.Context(), call, func(context.Context) error { return nil }, backoff, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 3, held.count)
	assert.Equal(t, []int{1, 2, 3}, asked)
}

// The wait between refused resumes doubles from the poll interval and
// stops growing at its cap.
func TestHeldRetryBackoffDoublesUpToItsCap(t *testing.T) {
	assert.Equal(t, 50*time.Millisecond, heldRetryBackoff(1))
	assert.Equal(t, 100*time.Millisecond, heldRetryBackoff(2))
	assert.Equal(t, 800*time.Millisecond, heldRetryBackoff(5))
	assert.Equal(t, time.Second, heldRetryBackoff(6))
	assert.Equal(t, time.Second, heldRetryBackoff(50))
}

// checkStoppedAt refuses an attempt the host's cancel did not stop before
// it reads the row: one that finished, one stopped by another cause, one
// with no cause of the host's, and one whose verdict is not a caller's
// cancel.
func TestCheckStoppedAtRefusesAnAttemptTheHostDidNotStop(t *testing.T) {
	cancelled := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeCancelledByCaller)}
	midCopyErr := fmt.Errorf("copy: %w (%w)", errCancelledMidCopy, context.Canceled)
	cases := map[string]attempt{
		"the run finished": {verdict: verdict.Verdict{Outcome: verdict.OutcomeExecutedViaCopyAndSwap}},
		"the verify stop's cause": {verdict: cancelled,
			err: fmt.Errorf("verify: %w (%w)", errCancelledMidVerify, context.Canceled)},
		"no cause of the host's":           {verdict: cancelled, err: context.Canceled},
		"the cause without a cancellation": {verdict: cancelled, err: fmt.Errorf("copy: %w", errCancelledMidCopy)},
		"a verdict coded otherwise": {verdict: verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: "execution-failed"},
			err: midCopyErr},
		"a verdict that is not failed": {verdict: verdict.Verdict{Outcome: verdict.OutcomeExecutedViaCopyAndSwap,
			Code: string(executor.CodeCancelledByCaller)}, err: midCopyErr},
	}
	for name, a := range cases {
		t.Run(name, func(t *testing.T) {
			var info attemptInfo
			err := checkStoppedAt(t.Context(), host{}, testutil.WorkloadTable{}, stopMidCopy, a, &info)
			require.ErrorIs(t, err, errNotStopped)
			assert.Empty(t, info.RowPhase, "the row is not read for an attempt the host did not stop")
		})
	}
}

// A call after a stop mid-copy resumed when it kept the stopped call's
// shadow and its first copying save is at or above the stopped watermark.
func TestCheckResumedAcceptsACopyThatCarriedOn(t *testing.T) {
	stopped := attemptInfo{Attempt: 1, ShadowOID: 16500, WatermarkAtStop: new(int64(2002))}
	for name, first := range map[string]int64{"at the stop": 2002, "beyond the stop": 9000, "complete": math.MaxInt64} {
		t.Run(name, func(t *testing.T) {
			resumed := attemptInfo{Attempt: 2, ShadowOID: 16500, Saves: []saveInfo{
				{Phase: checkpoint.PhaseCopying.String(), Watermark: new(first)},
				{Phase: checkpoint.PhaseVerifying.String(), Watermark: new(int64(math.MaxInt64))},
			}}
			assert.NoError(t, checkResumed(stopMidCopy, stopped, resumed))
		})
	}
}

// A call after a stop mid-copy that started over is refused: a new
// shadow, a first copying save that lands nothing as a fresh row's does,
// one below the stopped watermark, or no copying save at all.
func TestCheckResumedRefusesACopyThatStartedOver(t *testing.T) {
	stopped := attemptInfo{Attempt: 1, ShadowOID: 16500, WatermarkAtStop: new(int64(2002))}
	copying := checkpoint.PhaseCopying.String()
	verifying := saveInfo{Phase: checkpoint.PhaseVerifying.String(), Watermark: new(int64(math.MaxInt64))}
	cases := map[string]attemptInfo{
		"a new shadow": {Attempt: 2, ShadowOID: 16600, Saves: []saveInfo{{Phase: copying, Watermark: new(int64(9000))}, verifying}},
		"a fresh row":  {Attempt: 2, ShadowOID: 16500, Saves: []saveInfo{{Phase: copying}, verifying}},
		"below the stop": {Attempt: 2, ShadowOID: 16500, Saves: []saveInfo{
			{Phase: copying, Watermark: new(int64(400))}, verifying}},
		"no copying save": {Attempt: 2, ShadowOID: 16500, Saves: []saveInfo{verifying}},
	}
	for name, resumed := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, checkResumed(stopMidCopy, stopped, resumed), errNotResumed)
		})
	}
}

// A call after a stop mid-verify resumed when it kept the shadow and never
// went back to copying; one that copied again, or swapped in another
// table, is refused.
func TestCheckResumedHoldsAVerifyStopOutOfCopying(t *testing.T) {
	stopped := attemptInfo{Attempt: 2, ShadowOID: 16500}
	verifying := saveInfo{Phase: checkpoint.PhaseVerifying.String(), Watermark: new(int64(math.MaxInt64))}
	done := saveInfo{Phase: checkpoint.PhaseDone.String(), Watermark: new(int64(math.MaxInt64))}
	resumed := attemptInfo{Attempt: 3, ShadowOID: 16500, Saves: []saveInfo{verifying, done}}
	require.NoError(t, checkResumed(stopMidVerify, stopped, resumed))

	copiedAgain := attemptInfo{Attempt: 3, ShadowOID: 16500, Saves: []saveInfo{
		{Phase: checkpoint.PhaseCopying.String(), Watermark: new(int64(math.MaxInt64))}, verifying, done}}
	require.ErrorIs(t, checkResumed(stopMidVerify, stopped, copiedAgain), errNotResumed)

	otherTable := attemptInfo{Attempt: 3, ShadowOID: 16600, Saves: []saveInfo{verifying, done}}
	require.ErrorIs(t, checkResumed(stopMidVerify, stopped, otherTable), errNotResumed)
}

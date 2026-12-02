package loadproof_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// noRowPhase is the name a run's phase list gives the reads the kill poll
// made before the run had saved its checkpoint row.
const noRowPhase = "no_row"

// phaseSample is one read the kill poll made of the checkpoint row: the
// phase it saw, phaseNotSeen when the run had saved no row yet, and when
// the read returned.
type phaseSample struct {
	Phase checkpoint.Phase
	At    time.Time
}

// runPhase is one stretch of a run's phases in the record: a phase the
// kill poll saw at consecutive reads, with when it first and last saw it
// relative to the run's start, how many reads saw it, and how long it
// lasted: until the poll first saw the next stretch, or, for the last
// stretch, until the poll last saw it.
type runPhase struct {
	Phase           string `json:"phase"`
	FirstSeenMillis int64  `json:"first_seen_ms"`
	LastSeenMillis  int64  `json:"last_seen_ms"`
	DurationMillis  int64  `json:"duration_ms"`
	Polls           int    `json:"polls"`
}

// phaseName is a sampled phase's name in the record.
func phaseName(p checkpoint.Phase) string {
	if p == phaseNotSeen {
		return noRowPhase
	}
	return p.String()
}

// runPhases folds one run's samples, in the order the poll took them, into
// its stretches of phases, with times relative to started. A phase the row
// went back to is a stretch of its own. The durations come from the
// samples alone, so they sum to the time between the poll's first and last
// read; longestPollGap says how evenly the reads cover the run.
func runPhases(samples []phaseSample, started time.Time) []runPhase {
	var (
		phases []runPhase
		firsts []time.Time
		lasts  []time.Time
	)
	for _, s := range samples {
		n := len(phases)
		if n > 0 && phases[n-1].Phase == phaseName(s.Phase) {
			phases[n-1].Polls++
			lasts[n-1] = s.At
			continue
		}
		phases = append(phases, runPhase{Phase: phaseName(s.Phase), Polls: 1})
		firsts = append(firsts, s.At)
		lasts = append(lasts, s.At)
	}
	for i := range phases {
		end := lasts[i]
		if i+1 < len(phases) {
			end = firsts[i+1]
		}
		phases[i].FirstSeenMillis = firsts[i].Sub(started).Milliseconds()
		phases[i].LastSeenMillis = lasts[i].Sub(started).Milliseconds()
		phases[i].DurationMillis = end.Sub(firsts[i]).Milliseconds()
	}
	return phases
}

// longestPollGap is the longest time the poll went without reading the row
// in a run that started at started and exited at exited: from the start to
// the first read, between two consecutive reads, or from the last read to
// the exit, and the whole run when the poll made no read. A stall in the
// middle of a run shows here, where a stretch's duration would hide it.
func longestPollGap(samples []phaseSample, started, exited time.Time) time.Duration {
	var longest time.Duration
	prev := started
	for _, s := range samples {
		longest = max(longest, s.At.Sub(prev))
		prev = s.At
	}
	return max(longest, exited.Sub(prev))
}

// errPollReadNothing reports a run the kill poll made no read of the row
// in, so the run's phase list is empty.
var errPollReadNothing = errors.New("the kill poll read no row in the run")

// checkPolled requires the poll to have read the row at least once in a run
// of runMillis. The phase durations are reported, not asserted: they carry
// the poll's own read latency, which varies with the server's load.
func checkPolled(phases []runPhase, runMillis int64) error {
	if len(phases) == 0 {
		return fmt.Errorf("%w: a run of %dms", errPollReadNothing, runMillis)
	}
	return nil
}

// A run's samples fold into stretches of consecutive phases, a phase the
// row went back to included, each lasting until the next is first seen and
// the last until it was last seen; the durations sum to the time between
// the first and last read.
func TestRunPhasesFoldSamplesIntoStretches(t *testing.T) {
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return started.Add(time.Duration(ms) * time.Millisecond) }
	samples := []phaseSample{
		{phaseNotSeen, at(55)},
		{phaseNotSeen, at(105)},
		{checkpoint.PhaseCopying, at(160)},
		{checkpoint.PhaseCopying, at(210)},
		{checkpoint.PhaseCopying, at(260)},
		{checkpoint.PhaseCatchingUp, at(310)},
		{checkpoint.PhaseVerifying, at(365)},
		{checkpoint.PhaseCatchingUp, at(415)},
		{checkpoint.PhaseVerifying, at(470)},
		{checkpoint.PhaseVerifying, at(520)},
	}
	phases := runPhases(samples, started)
	assert.Equal(t, []runPhase{
		{Phase: noRowPhase, FirstSeenMillis: 55, LastSeenMillis: 105, DurationMillis: 105, Polls: 2},
		{Phase: "copying", FirstSeenMillis: 160, LastSeenMillis: 260, DurationMillis: 150, Polls: 3},
		{Phase: "catching_up", FirstSeenMillis: 310, LastSeenMillis: 310, DurationMillis: 55, Polls: 1},
		{Phase: "verifying", FirstSeenMillis: 365, LastSeenMillis: 365, DurationMillis: 50, Polls: 1},
		{Phase: "catching_up", FirstSeenMillis: 415, LastSeenMillis: 415, DurationMillis: 55, Polls: 1},
		{Phase: "verifying", FirstSeenMillis: 470, LastSeenMillis: 520, DurationMillis: 50, Polls: 2},
	}, phases)
	assert.Empty(t, runPhases(nil, started))
}

// The longest gap is found wherever it falls: before the first read, after
// the last, or between two reads in the middle of the run, the stall a
// stretch's duration absorbs. A run the poll never read is one gap.
func TestLongestPollGapFindsAStallAnywhereInTheRun(t *testing.T) {
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return started.Add(time.Duration(ms) * time.Millisecond) }
	reads := func(ms ...int) []phaseSample {
		var s []phaseSample
		for _, m := range ms {
			s = append(s, phaseSample{checkpoint.PhaseCopying, at(m)})
		}
		return s
	}
	assert.Equal(t, 70*time.Millisecond, longestPollGap(reads(50, 100, 150), started, at(220)), "after the last read")
	assert.Equal(t, 90*time.Millisecond, longestPollGap(reads(90, 140, 190), started, at(230)), "before the first read")
	assert.Equal(t, 29950*time.Millisecond, longestPollGap(reads(50, 100, 30050, 30100), started, at(30150)),
		"a stall between two reads in the middle of the run")
	assert.Equal(t, 100*time.Millisecond, longestPollGap(nil, started, at(100)), "no read at all")
}

// A run the poll read at least once passes, whatever its phase durations
// sum to; a run it never read fails, however short.
func TestCheckPolledFailsOnlyARunThePollNeverRead(t *testing.T) {
	phases := []runPhase{{Phase: "copying", FirstSeenMillis: 50, LastSeenMillis: 50, DurationMillis: 0, Polls: 1}}
	require.NoError(t, checkPolled(phases, 30000))
	require.ErrorIs(t, checkPolled(nil, 100), errPollReadNothing)
}

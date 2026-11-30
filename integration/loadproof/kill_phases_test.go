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

// phaseSumTolerance is how far the sum of a run's phase durations may fall
// from how long the run ran: the poll's first read comes a tick after the
// start and its last up to a tick before the exit, and each read takes its
// own time, so the two ends together miss up to a few intervals.
const phaseSumTolerance = 4 * killPollInterval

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
// read, which checkPhasesSpanRun holds to the run's own measured length.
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

// errPhasesDoNotSpanRun reports a run whose phase list does not account
// for the time it ran.
var errPhasesDoNotSpanRun = errors.New("the run's phases do not span the run")

// checkPhasesSpanRun holds a run's phase list to how long the run ran: the
// durations must sum to within phaseSumTolerance of runMillis, which they
// do only when the poll read the row from the run's start to its exit at
// its cadence and the list holds no read from another run.
func checkPhasesSpanRun(phases []runPhase, runMillis int64) error {
	if len(phases) == 0 {
		return fmt.Errorf("%w: the poll read no row in a run of %dms", errPhasesDoNotSpanRun, runMillis)
	}
	var sum int64
	for _, p := range phases {
		sum += p.DurationMillis
	}
	gap := time.Duration(runMillis-sum) * time.Millisecond
	if gap.Abs() > phaseSumTolerance {
		return fmt.Errorf("%w: the phases sum to %dms of a run of %dms, more than %s apart: %+v",
			errPhasesDoNotSpanRun, sum, runMillis, phaseSumTolerance, phases)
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
	// The reads span 55ms to 520ms: 465ms of a run that exited at 530ms.
	require.NoError(t, checkPhasesSpanRun(phases, 530))
	assert.Empty(t, runPhases(nil, started))
}

// The sum check fails a list that misses the run's start or end by more
// than the tolerance, as a poll that stopped reading or a list carrying
// another run's reads does, and a run the poll never read.
func TestCheckPhasesSpanRunHoldsTheSumToTheRun(t *testing.T) {
	phases := []runPhase{
		{Phase: "copying", FirstSeenMillis: 50, LastSeenMillis: 900, DurationMillis: 950, Polls: 18},
		{Phase: "verifying", FirstSeenMillis: 1000, LastSeenMillis: 1950, DurationMillis: 950, Polls: 19},
	}
	tolerance := phaseSumTolerance.Milliseconds()
	require.NoError(t, checkPhasesSpanRun(phases, 1900))
	require.NoError(t, checkPhasesSpanRun(phases, 1900+tolerance))
	require.NoError(t, checkPhasesSpanRun(phases, 1900-tolerance))
	require.ErrorIs(t, checkPhasesSpanRun(phases, 1900+tolerance+1), errPhasesDoNotSpanRun,
		"a run that went unread for longer than the tolerance")
	require.ErrorIs(t, checkPhasesSpanRun(phases, 1900-tolerance-1), errPhasesDoNotSpanRun,
		"phases that outlast the run hold reads from outside it")
	require.ErrorIs(t, checkPhasesSpanRun(nil, 1900), errPhasesDoNotSpanRun)
}

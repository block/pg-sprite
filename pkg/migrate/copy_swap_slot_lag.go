package migrate

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"

	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/verdict"
)

// largestPowerOfTwo is the largest power of two an int64 holds, where a
// suggested ceiling stops growing.
const largestPowerOfTwo int64 = 1 << 62

// slotLagStop is the slot's reading a live run's stop carries when the slot
// lag ceiling stopped it, or nil when the error carries none.
func slotLagStop(err error) *decode.SlotLagExceededError {
	lag, ok := errors.AsType[*decode.SlotLagExceededError](err)
	if !ok {
		return nil
	}
	return lag
}

// slotLagFields is the verdict's machine-readable account of the stop. A
// slot lag stop keeps the checkpoint row and the slot, so the run is
// resumable.
func slotLagFields(lag *decode.SlotLagExceededError) *verdict.SlotLag {
	return &verdict.SlotLag{
		Slot:                  lag.Slot,
		RetainedBytes:         lag.Retained,
		UnconfirmedBytes:      lag.Unconfirmed,
		CeilingBytes:          lag.Ceiling,
		SuggestedCeilingBytes: suggestedSlotLagCeiling(lag.Retained, lag.Ceiling),
		Resumable:             true,
	}
}

// suggestedSlotLagCeiling is the ceiling a stopped run is suggested to
// resume under: twice the WAL the slot retained, never below twice the
// ceiling it stopped at, rounded up to a power of two. The retained WAL
// bounds the unconfirmed WAL a resume is checked against, so the
// suggestion clears that check with the same again to spare for what the
// source writes while the run is stopped and while the resumed stream
// reads through the backlog.
func suggestedSlotLagCeiling(retained, ceiling int64) int64 {
	return powerOfTwoAtLeast(max(doubled(retained), doubled(ceiling)))
}

// doubled is twice n, held at the largest int64 instead of overflowing.
func doubled(n int64) int64 {
	if n > math.MaxInt64/2 {
		return math.MaxInt64
	}
	return 2 * n
}

// powerOfTwoAtLeast is the smallest power of two no less than n, held at
// largestPowerOfTwo; one for n below one.
func powerOfTwoAtLeast(n int64) int64 {
	if n <= 1 {
		return 1
	}
	if n > largestPowerOfTwo {
		return largestPowerOfTwo
	}
	return 1 << bits.Len64(uint64(n-1))
}

// slotLagStopDetail is the CLI operator's account of a live run the slot
// lag ceiling stopped, built from the slot's figures rather than the
// library's text, which names the library's option: a lead line saying
// what stopped the run and what it kept, the rerun that resumes it or the
// discard that frees the WAL, what the cause means, and how the resume
// checks the raised ceiling against the volume.
//
// A failure the run's error carries beside the stop, such as a table lock
// whose release failed, gets a last line of its own, so the operator sees
// every failure the run returned.
func slotLagStopDetail(lag *decode.SlotLagExceededError, table string, err error) string {
	suggested := suggestedSlotLagCeiling(lag.Retained, lag.Ceiling)
	lines := []string{
		slotLagLead(lag),
		fmt.Sprintf("Rerun the same statement with --slot-lag-ceiling %s to resume, or run pg-sprite discard %s to drop the run and free the WAL.",
			flagSize(suggested), table),
		slotLagCauseLine(lag),
		fmt.Sprintf("The resume checks the new ceiling against --free-disk, less the WAL the slot holds; pass the space free now, "+
			"and leave room for about %d times the new ceiling, which the slot can reach before the run stops.", decode.RetainedWALHardMultiple),
	}
	if beside := besideSlotLagStop(err); len(beside) > 0 {
		lines = append(lines, "The run also failed: "+strings.Join(beside, "; ")+".")
	}
	return strings.Join(lines, "\n")
}

// joinedError is an error that carries several errors, as errors.Join
// and a fmt.Errorf with more than one %w make.
type joinedError interface {
	error
	Unwrap() []error
}

// besideSlotLagStop is the text of every failure err carries beside its
// slot lag stop: the branches of a joined error that do not lead to the
// stop. A wrapping that leads to the stop adds nothing, since the stop's
// own lines already say what it carries.
func besideSlotLagStop(err error) []string {
	if joined, ok := errors.AsType[joinedError](err); ok {
		var beside []string
		for _, branch := range joined.Unwrap() {
			if slotLagStop(branch) != nil {
				beside = append(beside, besideSlotLagStop(branch)...)
				continue
			}
			beside = append(beside, branch.Error())
		}
		return beside
	}
	return nil
}

// slotLagLead is the detail's first line: the measure that crossed the
// ceiling and what the stop kept.
func slotLagLead(lag *decode.SlotLagExceededError) string {
	const kept = "; the checkpoint row and the slot stay."
	switch lag.Cause {
	case decode.SlotLagStreamBehind:
		return fmt.Sprintf("stopped: slot %s has %s of WAL its stream has not confirmed, over the %s slot-lag ceiling",
			lag.Slot, humanSize(lag.Unconfirmed), humanSize(lag.Ceiling)) + kept
	case decode.SlotLagWALRetained:
		return fmt.Sprintf("stopped: slot %s holds %s of WAL, over the %s slot-lag ceiling",
			lag.Slot, humanSize(lag.Retained), humanSize(lag.Ceiling)) + kept
	case decode.SlotLagWALRetainedHardLimit:
		return fmt.Sprintf("stopped: slot %s holds %s of WAL, past %d times the %s slot-lag ceiling",
			lag.Slot, humanSize(lag.Retained), decode.RetainedWALHardMultiple, humanSize(lag.Ceiling)) + kept
	default:
		return fmt.Sprintf("stopped: slot %s holds %s of WAL, %s of it unconfirmed, over the %s slot-lag ceiling (cause %q)",
			lag.Slot, humanSize(lag.Retained), humanSize(lag.Unconfirmed), humanSize(lag.Ceiling), lag.Cause) + kept
	}
}

// heldBack is what the two causes whose stream kept up share: what holds
// the WAL back, and what ending it does.
const heldBack = "an open or prepared write transaction on the source (see pg_stat_activity, pg_prepared_xacts), or %s. " +
	"Ending such a transaction also lets the run resume under the same ceiling."

// slotLagCauseLine says what the cause means and what changes it.
func slotLagCauseLine(lag *decode.SlotLagExceededError) string {
	switch lag.Cause {
	case decode.SlotLagStreamBehind:
		return "The source's writes outran the stream; the slot keeps that WAL and grows while the run is stopped, " +
			"and a resume is refused while the slot holds more unconfirmed WAL than its ceiling, so resume soon. " +
			fmt.Sprintf("Dropping the slot by hand (pg_drop_replication_slot('%s')) keeps the copy for a fresh slot.", lag.Slot) +
			deadlocksText(lag.Deadlocks)
	case decode.SlotLagWALRetained:
		return fmt.Sprintf("The stream kept up (%s behind); the server held the WAL back: ", humanSize(lag.Unconfirmed)) +
			fmt.Sprintf(heldBack, "more writes per release interval than the ceiling holds")
	case decode.SlotLagWALRetainedHardLimit:
		return fmt.Sprintf("The stream kept up (%s behind); the slot passed the hard limit before the server released WAL: ", humanSize(lag.Unconfirmed)) +
			fmt.Sprintf(heldBack, "writes faster than the server releases WAL")
	default:
		return "This build does not name the cause; the figures above are the slot's at the stop."
	}
}

// deadlocksText is what the cause line adds for a run of deadlocked
// flushes in progress at a stream-behind stop, and nothing when none was.
func deadlocksText(d decode.CatchupDeadlocks) string {
	if d.Consecutive == 0 {
		return ""
	}
	return fmt.Sprintf(" The catch-up's flushes into the shadow were also deadlocking with the copy (%d in a row); that must ease too.", d.Consecutive)
}

// flagSize spells n the way --slot-lag-ceiling takes it: in the largest
// binary unit that divides it exactly, else in bytes.
func flagSize(n int64) string {
	units := []struct {
		suffix string
		bytes  int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}
	for _, u := range units {
		if n >= u.bytes && n%u.bytes == 0 {
			return fmt.Sprintf("%d%s", n/u.bytes, u.suffix)
		}
	}
	return fmt.Sprintf("%d", n)
}

// humanSize renders a byte count in binary units, exact when the count is a
// whole number of the unit, else to one decimal. Copied from pkg/decode's
// humanBytes, which is unexported.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	value := float64(n) / unit
	i := 0
	for value >= unit && i < len(units)-1 {
		value /= unit
		i++
	}
	if value == math.Trunc(value) {
		return fmt.Sprintf("%.0f %s", value, units[i])
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}

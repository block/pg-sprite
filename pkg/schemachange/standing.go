package schemachange

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// StandingRunError names what a run that stopped short of its swap leaves
// standing when a refusal stops it, or refuses its resume, while its
// checkpoint row stands for this target: the shadow it built, its hold on
// the source, and its checkpoint row. None of them is released by the
// refusal. They stand until the run is resumed, where acting on the
// refusal's cause lets it go on, or started over (RunOptions.Restart) or
// discarded (Runner.Discard), the two ways past a run that cannot go on as
// it is. A live run's slot keeps the server's WAL from the row's applied
// position on for as long as it stands. It rides beside the refusal, read
// with errors.As, so a front door can name the leftovers and its own
// spelling of the ways past them without parsing the refusal's text.
//
// Whether the run can resume is the refusal's cause, not this error's:
// after CauseCopyConversionDrift (undo the catalog change),
// CauseResumeSlotHeld (wait for the holder to let go), and
// CauseResumeSlotBacklog (raise the slot lag ceiling) the same run goes on;
// after CauseResumeRowMismatch, CauseResumeSourceChanged, CauseSchemaDrift,
// and CauseFidelityDrift it is started over or discarded. A
// CauseResumeShadowGone refusal carries none, since the run's shadow is
// gone, though its row and its hold, the slot that retains WAL or the fence
// that refuses writes, still stand until a restart or a discard: a host
// that reports retained WAL or blocked writes reads that refusal by its
// cause.
type StandingRunError struct {
	// Schema and Table name the source the run changes.
	Schema string
	Table  string
	// Shadow is the shadow table the run built, in Schema.
	Shadow string
	// Hold is what keeps the stopped run's place on the source: a live
	// run's replication slot, or the write fence of a run that blocked
	// writes.
	Hold StandingHold
	// Slot and Publication are a live run's replication slot and
	// publication, empty when Hold is HoldWriteFence.
	Slot        string
	Publication string
	// Phase is the phase the checkpoint row stands in.
	Phase checkpoint.Phase
}

// StandingHold is the kind of hold a stopped run keeps on its source.
type StandingHold string

const (
	// HoldReplicationSlot is a live run's replication slot and
	// publication; the slot retains the server's WAL while it stands.
	HoldReplicationSlot StandingHold = "replication-slot"
	// HoldWriteFence is the write fence of a run that blocked writes,
	// which refuses every write to the source while it stands.
	HoldWriteFence StandingHold = "write-fence"
)

// Error implements the error interface. It names the leftovers only: the
// way past them depends on the refusal's cause, which the refusal beside it
// states.
func (e *StandingRunError) Error() string {
	return fmt.Sprintf("the stopped run leaves %s", e.Leftovers())
}

// Leftovers lists what the stopped run leaves standing, in the order a
// discard drops it: the shadow, the hold, the row.
func (e *StandingRunError) Leftovers() string {
	var hold string
	switch e.Hold {
	case HoldReplicationSlot:
		hold = fmt.Sprintf("replication slot %s, which retains WAL on the server until it is dropped", e.Slot)
		if e.Publication != "" {
			hold += fmt.Sprintf(", publication %s", e.Publication)
		}
	case HoldWriteFence:
		hold = fmt.Sprintf("the write fence on %s.%s", e.Schema, e.Table)
	default:
		hold = fmt.Sprintf("a hold of unknown kind %q", e.Hold)
	}
	return fmt.Sprintf("shadow table %s.%s, %s, and the checkpoint row in phase %s", e.Schema, e.Shadow, hold, e.Phase)
}

// standingRun is what the run cp records leaves standing. A row that names
// a slot is a live run's; one that names none is a run that blocked writes.
func standingRun(cp checkpoint.Checkpoint) *StandingRunError {
	hold := HoldWriteFence
	if cp.SlotName != "" {
		hold = HoldReplicationSlot
	}
	return &StandingRunError{
		Schema:      cp.Schema,
		Table:       cp.Table,
		Shadow:      cp.ShadowTable,
		Hold:        hold,
		Slot:        cp.SlotName,
		Publication: cp.PublicationName,
		Phase:       cp.Phase,
	}
}

// withStandingRun adds to a refusal the run's phases return, once dispatch
// has accepted the row cp as this target's, what that run leaves standing,
// so the caller learns what it is paying for and how to get past it: the
// cutover gate's cutover-schema-drift and cutover-fidelity-drift, a
// copy-conversion-drift the copy, the verification, or the catch-up meets,
// and the slot readings a live resume is refused on, resume-slot-held and
// resume-slot-backlog. The refusal is kept as returned, wrappers and all;
// any other error is returned unchanged. A slot of the derived name that
// is not the route's (resume-slot-foreign) names nothing: the hold the
// row records is not what stands under its name, and neither a restart
// nor a discard drops it.
func withStandingRun(err error, cp checkpoint.Checkpoint) error {
	switch RefusalCauseOf(err) {
	case CauseSchemaDrift, CauseFidelityDrift, CauseCopyConversionDrift, CauseResumeSlotHeld, CauseResumeSlotBacklog:
		return leavesStanding(err, cp)
	default:
		return err
	}
}

// leavesStanding joins to refusal what the run cp records leaves standing,
// keeping the refusal's own text free of the library's remedy.
func leavesStanding(refusal error, cp checkpoint.Checkpoint) error {
	return fmt.Errorf("%w; %w", refusal, standingRun(cp))
}

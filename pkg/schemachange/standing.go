package schemachange

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// StandingRunError names what a run that stopped short of its swap leaves
// standing when it stops on a table changed under it: the shadow it
// built, its hold on the source, and its checkpoint row. None of them is
// released by the stop, and the run cannot go on as it is, so they stand
// until the run is started over (RunOptions.Restart) or discarded
// (Runner.Discard). A live run's slot keeps the server's WAL from the
// row's applied position on for as long as it stands. It rides beside
// the refusal that stopped the run, read with errors.As, so a front door
// can name the leftovers and its own spelling of the two ways past them
// without parsing the refusal's text.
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

// Error implements the error interface.
func (e *StandingRunError) Error() string {
	return fmt.Sprintf("the stopped run leaves %s; start it over with RunOptions.Restart or end it with Runner.Discard", e.Leftovers())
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

// withStandingRun adds to a refusal that stops the run on a table changed
// under it at the cutover gate — cutover-schema-drift or
// cutover-fidelity-drift — what the run cp records leaves standing, so the
// caller learns what it is paying for and how to get past it. The refusal
// is kept as returned, wrappers and all; any other error is returned
// unchanged.
func withStandingRun(err error, cp checkpoint.Checkpoint) error {
	switch RefusalCauseOf(err) {
	case CauseSchemaDrift, CauseFidelityDrift:
		return fmt.Errorf("%w; %w", err, standingRun(cp))
	default:
		return err
	}
}

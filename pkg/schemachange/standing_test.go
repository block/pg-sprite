package schemachange

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// A run the cutover gate stops on a changed table, a run stopped on a
// catalog changed under its conversions, and a live resume refused on its
// slot's reading keep their refusal, cause and wrappers alike, and carry
// what the row says the run leaves; a slot of the derived name that is not
// the route's is not the row's hold, and carries nothing more.
func TestWithStandingRunNamesWhatAStoppedRunLeaves(t *testing.T) {
	cp := checkpoint.Checkpoint{Schema: "public", Table: "c200", ShadowTable: "_pgsprite_c200_new",
		SlotName: "pgsprite_c200", PublicationName: "pgsprite_c200", Phase: checkpoint.PhaseVerifying}
	for _, cause := range []RefusalCause{CauseSchemaDrift, CauseFidelityDrift, CauseCopyConversionDrift, CauseResumeSlotHeld, CauseResumeSlotBacklog} {
		gate := fmt.Errorf("gate: %w", refuse(cause, nil, "source public.c200 changed"))
		err := withStandingRun(gate, cp)
		assert.Equal(t, cause, RefusalCauseOf(err))
		assert.ErrorIs(t, err, ErrInvariantViolation)
		standing, ok := errors.AsType[*StandingRunError](err)
		require.True(t, ok, "cause %s carries what the run leaves", cause)
		assert.Equal(t, StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: HoldReplicationSlot,
			Slot: "pgsprite_c200", Publication: "pgsprite_c200", Phase: checkpoint.PhaseVerifying}, *standing)
	}

	foreign := refuse(CauseResumeSlotForeign, nil, "the slot of the derived name is not this route's")
	assert.Same(t, foreign, withStandingRun(foreign, cp))
}

// The leftovers name the hold the run's kind keeps: a live run's slot,
// which retains WAL, and its publication; a quiesced run's write fence.
func TestStandingRunLeftoversNameTheHold(t *testing.T) {
	live := StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: HoldReplicationSlot,
		Slot: "pgsprite_c200", Publication: "pgsprite_c200", Phase: checkpoint.PhaseVerifying}
	assert.Equal(t, "shadow table public._pgsprite_c200_new, replication slot pgsprite_c200, which retains WAL on the server until it is dropped, "+
		"publication pgsprite_c200, and the checkpoint row in phase verifying", live.Leftovers())

	quiesced := StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: HoldWriteFence, Phase: checkpoint.PhaseCopying}
	assert.Equal(t, "shadow table public._pgsprite_c200_new, the write fence on public.c200, and the checkpoint row in phase copying", quiesced.Leftovers())

	// The row decides the kind: one naming a slot is a live run's, one
	// naming none is a run that blocked writes.
	assert.Equal(t, HoldReplicationSlot, standingRun(checkpoint.Checkpoint{Schema: "public", Table: "c200", SlotName: "pgsprite_c200"}).Hold)
	assert.Equal(t, HoldWriteFence, standingRun(checkpoint.Checkpoint{Schema: "public", Table: "c200"}).Hold)
}

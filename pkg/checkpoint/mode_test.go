package checkpoint

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A run that blocked writes names neither a slot nor a publication, a live
// run names both, and a row that names only one records neither mode.
func TestRowModeFromSlotAndPublication(t *testing.T) {
	assert.True(t, BlockedWrites("", ""))
	assert.False(t, StreamedWrites("", ""))

	assert.False(t, BlockedWrites("pgsprite_b32f988b", "pgsprite_b32f988b"))
	assert.True(t, StreamedWrites("pgsprite_b32f988b", "pgsprite_b32f988b"))

	assert.False(t, BlockedWrites("pgsprite_b32f988b", ""))
	assert.False(t, StreamedWrites("pgsprite_b32f988b", ""))
	assert.False(t, BlockedWrites("", "pgsprite_b32f988b"))
	assert.False(t, StreamedWrites("", "pgsprite_b32f988b"))
}

// A row's mode follows its slot and publication in every phase, except
// that a row naming neither in a phase only a run that streams writes
// enters records no mode: no run that blocks writes leaves it.
func TestRowModeInEveryPhase(t *testing.T) {
	const name = "pgsprite_b32f988b"
	for p := PhaseCopying; p <= PhaseFailed; p++ {
		assert.Equal(t, ModeStreamedWrites, RowMode(name, name, p), p.String())
		assert.Equal(t, ModeNeither, RowMode(name, "", p), p.String())
		assert.Equal(t, ModeNeither, RowMode("", name, p), p.String())
	}
	for _, p := range []Phase{PhaseCopying, PhaseVerifying, PhaseCutover, PhaseDone, PhaseFailed} {
		assert.Equal(t, ModeBlockedWrites, RowMode("", "", p), p.String())
	}
	for _, p := range []Phase{PhaseCatchingUp, PhaseReconciling} {
		assert.Equal(t, ModeNeither, RowMode("", "", p), p.String())
	}
}

// An unfinished row is judged by its stored phase name; a name this engine
// does not know, which a newer engine left, is judged by the slot and
// publication alone.
func TestUnfinishedModeReadsThePhaseName(t *testing.T) {
	assert.Equal(t, ModeNeither, Unfinished{Phase: "catching_up"}.Mode())
	assert.Equal(t, ModeBlockedWrites, Unfinished{Phase: "verifying"}.Mode())
	assert.Equal(t, ModeBlockedWrites, Unfinished{Phase: "phase_from_a_newer_engine"}.Mode())
	assert.Equal(t, ModeStreamedWrites, Unfinished{Phase: "catching_up", SlotName: "pgsprite_b32f988b", PublicationName: "pgsprite_b32f988b"}.Mode())
}

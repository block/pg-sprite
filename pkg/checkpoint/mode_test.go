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

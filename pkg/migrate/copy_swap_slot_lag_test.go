package migrate

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The suggested ceiling is twice the retained WAL, never below twice the
// ceiling the run stopped at, rounded up to a power of two, so a value
// already a power of two is kept and one past it moves to the next.
func TestSuggestedSlotLagCeiling(t *testing.T) {
	cases := []struct {
		name               string
		retained, ceiling  int64
		suggested          int64
		suggestedFlagValue string
	}{
		{"twice the retained WAL rounds up to the next power of two", 250_295_091, 64 << 20, 512 << 20, "512MiB"},
		{"twice the retained WAL already a power of two is kept", 256 << 20, 64 << 20, 512 << 20, "512MiB"},
		{"one byte past a power of two moves to the next", 256<<20 + 1, 64 << 20, 1 << 30, "1GiB"},
		{"never below twice the ceiling", 65 << 20, 100 << 20, 256 << 20, "256MiB"},
		{"twice a power-of-two ceiling is the floor", 64<<20 + 1, 128 << 20, 256 << 20, "256MiB"},
		// Twice the retained WAL alone would be 32 MiB, under the ceiling
		// that just stopped the run.
		{"retained WAL far below the ceiling still suggests twice the ceiling", 10 << 20, 100 << 20, 256 << 20, "256MiB"},
		{"a ceiling of one byte suggests at least two", 1, 1, 2, "2"},
		{"a retained WAL near the largest int64 holds at the largest power of two", math.MaxInt64 - 1, 1 << 30, 1 << 62, "4194304TiB"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := suggestedSlotLagCeiling(c.retained, c.ceiling)
			assert.Equal(t, c.suggested, got)
			assert.Equal(t, c.suggestedFlagValue, flagSize(got))
		})
	}
}

// The suggestion is spelled as --slot-lag-ceiling takes it: the largest
// binary unit that divides it exactly, else plain bytes.
func TestFlagSize(t *testing.T) {
	assert.Equal(t, "1023", flagSize(1023))
	assert.Equal(t, "1KiB", flagSize(1<<10))
	assert.Equal(t, "1536KiB", flagSize(3<<19))
	assert.Equal(t, "64MiB", flagSize(64<<20))
	assert.Equal(t, "2TiB", flagSize(2<<40))
}

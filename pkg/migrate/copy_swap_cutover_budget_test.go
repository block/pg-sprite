package migrate

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/schemachange"
)

// The cutover budgets reach the Runner as the swap's lock attempts and the
// lock timeout of each attempt, and zero stays zero, so a policy that sets
// neither cuts over under the swap's own defaults.
func TestCopySwapCutoverBudgetsReachTheRunner(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{CutoverLockAttempts: 2, LockTimeout: time.Second}.runOptions(logger).Cutover
	assert.Equal(t, schemachange.CutoverOptions{
		Options:      schemachange.Options{LockTimeout: time.Second},
		LockAttempts: 2,
	}, got)

	assert.Equal(t, schemachange.CutoverOptions{}, CopySwapOptions{}.runOptions(logger).Cutover,
		"an unset budget leaves the swap's defaults in place")
}

// An opened route refuses, before any database work, a cutover budget the
// swap could not honour: attempts outside one to the cap, a lock timeout
// PostgreSQL would read as no timeout, and one whose two lock waits, on the
// source and the shadow in one statement, the swap's 30s statement timeout
// could cut short with no retry. A closed route reads neither field, so a
// host that shares one lock timeout with its native budget is not refused.
func TestCopySwapCutoverBudgetsAreBounded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
		timeout  time.Duration
		// refused is the field the refusal names; empty for an admitted
		// budget.
		refused string
	}{
		{name: "defaults"},
		{name: "a tightened budget", attempts: 1, timeout: time.Millisecond},
		{name: "the most attempts", attempts: schemachange.MaxLockAttempts, timeout: 14999 * time.Millisecond},
		{name: "negative attempts", attempts: -1, refused: "Options.CopySwap.CutoverLockAttempts"},
		{name: "attempts above the cap", attempts: schemachange.MaxLockAttempts + 1, refused: "Options.CopySwap.CutoverLockAttempts"},
		{name: "a negative lock timeout", timeout: -time.Second, refused: "Options.CopySwap.LockTimeout"},
		{name: "a lock timeout below a millisecond", timeout: 999 * time.Microsecond, refused: "Options.CopySwap.LockTimeout"},
		{name: "a lock timeout of half the statement timeout", timeout: 15 * time.Second, refused: "Options.CopySwap.LockTimeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			opts.CopySwap = CopySwapOptions{Enabled: true, CutoverLockAttempts: tc.attempts, LockTimeout: tc.timeout}
			err := opts.validate()
			if tc.refused != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.refused, "the refusal names the field")
				return
			}
			require.NoError(t, err)
		})
	}

	t.Run("a closed route reads neither", func(t *testing.T) {
		opts := DefaultOptions()
		opts.CopySwap = CopySwapOptions{CutoverLockAttempts: -1, LockTimeout: 45 * time.Second}
		require.NoError(t, opts.validate())
	})
}

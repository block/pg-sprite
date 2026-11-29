package cli

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// --cutover-attempts and --lock-timeout are how an operator sets the
// window a reader-blocked copy-and-swap cutover stops in: the attempts
// reach the policy as typed, and --lock-timeout, the lock budget every
// native step runs under, is the cutover's per-attempt lock timeout too.
// Left off, the policy carries zero attempts, the engine's own default of
// five, and the 3s flag default, which is the engine's own lock timeout,
// so a run with no flags cuts over exactly as one with no policy does.
func TestCutoverBudgetFlagsReachTheCopySwapPolicy(t *testing.T) {
	got := parseMigrate(t, "--copy-and-swap", "--cutover-attempts", "2", "--lock-timeout", "1s").options(nil).CopySwap
	assert.Equal(t, 2, got.CutoverLockAttempts)
	assert.Equal(t, time.Second, got.CutoverLockTimeout)

	defaults := parseMigrate(t, "--copy-and-swap").options(nil).CopySwap
	assert.Zero(t, defaults.CutoverLockAttempts, "zero is the engine's own default of five")
	assert.Equal(t, dbconn.DefaultLockTimeout, defaults.CutoverLockTimeout)
}

// An attempt count outside one to ten, zero included, and, with the route
// open, a lock timeout no shorter than 15s, half the swap's 30s statement
// timeout since the swap waits for two locks in one statement, are
// usage errors: exit 1 with the flag named on stderr and nothing on stdout,
// before anything dials the server. Zero is refused rather than read as
// the default so a typed value always means the attempts it spells.
func TestCutoverBudgetFlagsRefuseAnUnboundedBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string
		want string
	}{
		{name: "zero attempts", flag: "--cutover-attempts=0", want: "--cutover-attempts"},
		{name: "negative attempts", flag: "--cutover-attempts=-1", want: "--cutover-attempts"},
		{name: "attempts above the cap", flag: "--cutover-attempts=11", want: "--cutover-attempts"},
		{name: "lock timeout of half the statement timeout", flag: "--lock-timeout=15s", want: "--lock-timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Main([]string{
				"migrate", "--json", "--copy-and-swap",
				"--url", "postgres://user@127.0.0.1:1/app",
				"--alter", "ALTER TABLE t ALTER COLUMN c TYPE bigint",
				tc.flag,
			}, "test", &stdout, &stderr)
			assert.Equal(t, exitFailed, code)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), tc.want)
		})
	}
}

// A lock timeout of 15s or more is still a native step's budget to set:
// with the copy-and-swap route closed, the cutover never runs, so the
// grammar does not refuse it.
func TestALongLockTimeoutIsRefusedOnlyWithTheRouteOpen(t *testing.T) {
	c := parseMigrate(t, "--lock-timeout", "45s")
	assert.Equal(t, 45*time.Second, c.LockTimeout)
}

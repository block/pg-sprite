package cli

import (
	"bytes"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// parseDiscard parses a discard command line with a URL that is never
// dialled.
func parseDiscard(t *testing.T, args ...string) *DiscardCmd {
	t.Helper()
	c := New("test")
	k, err := kong.New(c, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse(append([]string{
		"discard",
		"--url", "postgres://user@localhost:5432/app",
		"public.orders",
	}, args...))
	require.NoError(t, err)
	return &c.Discard
}

// --lock-timeout reaches the lock_timeout of the discard's drops, the
// shadow drop and the write fence removal, as it does a copy-and-swap
// run's steps. Left off, it is the 3s flag default, which is the engine's
// own lock timeout, so a discard with no flag waits exactly as one with no
// policy does.
func TestDiscardLockTimeoutReachesTheDrops(t *testing.T) {
	got := parseDiscard(t, "--lock-timeout", "1s").runOptions()
	assert.Equal(t, time.Second, got.Shadow.LockTimeout)

	defaults := parseDiscard(t).runOptions()
	assert.Equal(t, dbconn.DefaultLockTimeout, defaults.Shadow.LockTimeout)
}

// A lock timeout no shorter than the drops' 30s statement timeout is a
// usage error: exit 1 with the flag named on stderr and nothing on stdout,
// before anything dials the server. Just under it is accepted.
func TestDiscardRefusesALockTimeoutNoShorterThanTheStatementTimeout(t *testing.T) {
	for _, flag := range []string{"--lock-timeout=30s", "--lock-timeout=1m"} {
		t.Run(flag, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Main([]string{
				"discard", "--json",
				"--url", "postgres://user@127.0.0.1:1/app",
				flag,
				"public.orders",
			}, "test", &stdout, &stderr)
			assert.Equal(t, exitFailed, code)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "--lock-timeout")
		})
	}

	accepted := parseDiscard(t, "--lock-timeout", "29s")
	assert.NoError(t, accepted.Validate())
}

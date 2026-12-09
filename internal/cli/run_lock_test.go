package cli

import (
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/migrate"
)

// parseMigrateErr parses a migrate command line the way the binary does and
// returns the grammar's error.
func parseMigrateErr(t *testing.T, args ...string) error {
	t.Helper()
	k, err := kong.New(New("test"), kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse(append([]string{"migrate", "--url", "postgres://user@localhost:5432/app",
		"--alter", "ALTER TABLE public.t ADD COLUMN c int"}, args...))
	return err
}

// An application names its key the way its source spells it, in hex or in
// decimal, and both reach the engine as the same bigint: the hex form of a
// key whose high bit is clear is the decimal form, read in base 16.
func TestRunLockKeyParsesDecimalAndHex(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
	}{
		{"0x62757a7a64656c31", 0x62757a7a64656c31},
		{"0X62757A7A64656C31", 0x62757a7a64656c31},
		{"7094711454081051697", 0x62757a7a64656c31},
		{"-42", -42},
		{"0", 0},
		{"010", 10},
	} {
		got, err := parseRunLockKey(tc.in)
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

// A key that is not one bigint is refused rather than truncated or read in
// a base the operator did not write: a hex value past the signed range, a
// sign after 0x, and the octal and binary prefixes strconv would accept.
func TestRunLockKeyRefusesWhatIsNotOneBigint(t *testing.T) {
	for _, in := range []string{"", "0x", "0x8000000000000000", "0x-1", "0o17", "0b101", "9223372036854775808", "12ab"} {
		_, err := parseRunLockKey(in)
		assert.Error(t, err, in)
	}
}

// The flags reach the engine's policy as one RunLock, and without --run-lock
// the policy holds no lock, whatever --run-lock-wait defaults to.
func TestRunLockFlagsReachOptions(t *testing.T) {
	c := parseMigrate(t, "--run-lock", "0x62757a7a64656c31", "--run-lock-wait", "5s")
	assert.Equal(t, &migrate.RunLock{Key: 0x62757a7a64656c31, Wait: 5 * time.Second}, c.options(nil).RunLock)

	c = parseMigrate(t, "--run-lock=-7")
	assert.Equal(t, &migrate.RunLock{Key: -7, Wait: migrate.DefaultRunLockWait}, c.options(nil).RunLock)

	assert.Nil(t, parseMigrate(t).options(nil).RunLock)
}

// A wait with no key to wait for, a negative wait, and a key past bigint's
// range are refused by the grammar.
func TestRunLockGrammarRefusals(t *testing.T) {
	require.ErrorContains(t, parseMigrateErr(t, "--run-lock-wait", "5s"), "--run-lock-wait requires --run-lock")
	require.ErrorContains(t, parseMigrateErr(t, "--run-lock", "1", "--run-lock-wait=-1s"), "--run-lock-wait must not be negative")
	require.Error(t, parseMigrateErr(t, "--run-lock", "0x8000000000000000"))
}

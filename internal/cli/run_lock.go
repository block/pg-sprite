package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/alecthomas/kong"

	"github.com/block/pg-sprite/pkg/migrate"
)

// runLockKey is the --run-lock flag: one bigint advisory lock key, written
// in decimal or as 0x-prefixed hexadecimal. set tells a key of zero from an
// absent flag.
type runLockKey struct {
	key int64
	set bool
}

// UnmarshalText implements encoding.TextUnmarshaler so kong can parse the
// flag directly.
func (k *runLockKey) UnmarshalText(text []byte) error {
	key, err := parseRunLockKey(string(text))
	if err != nil {
		return err
	}
	*k = runLockKey{key: key, set: true}
	return nil
}

// parseRunLockKey reads a bigint advisory lock key: a decimal integer, which
// may be negative, or 0x followed by hexadecimal digits, which must fit in a
// signed 64-bit integer as PostgreSQL's bigint does. Other prefixes, such as
// 0o or 0b, are refused rather than read in another base, and a leading zero
// is read as decimal.
func parseRunLockKey(s string) (int64, error) {
	if digits, ok := strings.CutPrefix(strings.ToLower(s), "0x"); ok {
		if strings.HasPrefix(digits, "-") || strings.HasPrefix(digits, "+") {
			return 0, fmt.Errorf("--run-lock %q is not a bigint in hexadecimal: a sign goes before a decimal key, not after 0x", s)
		}
		key, err := strconv.ParseInt(digits, 16, 64)
		if err != nil {
			return 0, fmt.Errorf("--run-lock %q is not a bigint in hexadecimal: %w", s, err)
		}
		return key, nil
	}
	key, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("--run-lock %q is not a bigint in decimal or 0x hexadecimal: %w", s, err)
	}
	return key, nil
}

// runLock is the run lock policy this command wires from --run-lock and
// --run-lock-wait; nil when --run-lock is absent.
func (c *MigrateCmd) runLock() *migrate.RunLock {
	if !c.RunLock.set {
		return nil
	}
	return &migrate.RunLock{Key: c.RunLock.key, Wait: c.RunLockWait}
}

// validateRunLock refuses a --run-lock-wait with no key to wait for, and a
// negative wait.
func (c *MigrateCmd) validateRunLock(kctx *kong.Context) error {
	if !c.RunLock.set && flagSupplied(kctx, "run-lock-wait") {
		return errors.New("--run-lock-wait requires --run-lock: it bounds the wait for that key")
	}
	if c.RunLockWait < 0 {
		return fmt.Errorf("--run-lock-wait must not be negative, got %s", c.RunLockWait)
	}
	return nil
}

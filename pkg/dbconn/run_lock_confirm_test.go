package dbconn

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A holder with the lock session's PID is the session only when it started
// when the session did: a PID is unique only within one server, so a backend
// of the same PID that started at another time is a session on another
// server, and the run lock is lost to the run. A start the confirming role
// cannot read leaves the holder unproven, which is not a loss.
func TestRunLockConfirmMatchesTheHolderByBackendStart(t *testing.T) {
	started := time.Date(2026, 12, 14, 9, 30, 0, 123456000, time.UTC)
	s := &RunLockSession{lockSession: lockSession{pid: 4242, backendStart: started}, key: 7}
	name := RunLockName(7)

	require.NoError(t, s.confirmStart(RunLockHolder{PID: 4242, Mode: RunLockModeExclusive, BackendStart: started}, name))

	other := s.confirmStart(RunLockHolder{PID: 4242, Mode: RunLockModeExclusive, BackendStart: started.Add(time.Second)}, name)
	assert.ErrorIs(t, other, ErrRunLockLost, "a backend of the same PID that started at another time is not the session")
	assert.ErrorIs(t, other, ErrInvariantViolation)

	hidden := s.confirmStart(RunLockHolder{PID: 4242, Mode: RunLockModeExclusive}, name)
	assert.ErrorIs(t, hidden, ErrRunLockUnconfirmed)
	assert.NotErrorIs(t, hidden, ErrRunLockLost, "an unreadable start proves nothing lost")
}

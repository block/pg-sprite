package migrate

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

const eventsAttach2026 = `
	ALTER TABLE app.events
	    ATTACH PARTITION app.events_2026
	    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`

// The online attach's upfront stops are refusals: a table the operator can
// fix is environmental. A DEFAULT partition's write window is refused apart,
// by design, naming the acknowledgement that accepts it. Any other stop,
// such as a lost lock session, is not a refusal and ends in a failed
// verdict.
func TestOnlineAttachRefusalClassifiesTheUpfrontStops(t *testing.T) {
	r, ok := onlineAttachRefusal(fmt.Errorf("attach: %w", executor.ErrAttachPartitionTable))
	require.True(t, ok)
	assert.Equal(t, verdict.Environmental(verdict.ReasonUnsupportedStatement), r)

	st, err := statement.ParseOne(eventsAttach2026)
	require.NoError(t, err)
	v := defaultWindowRefusalVerdict(st, fmt.Errorf("attach: %w", executor.ErrAttachPartitionDefaultWindow))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassByDesign, v.Class)
	assert.Equal(t, verdict.CauseDefaultWriteWindow, v.Cause, "a host routes the opt-in on the cause, not the detail")
	assert.Contains(t, v.Detail, "--accept-default-write-window app.events")
	assert.Contains(t, v.Detail, `Options.AcceptDefaultWriteWindow = "app.events"`)
	assert.Contains(t, v.Detail, "nothing was added to either table")

	_, ok = onlineAttachRefusal(fmt.Errorf("attach: %w", dbconn.ErrTableLockLost))
	assert.False(t, ok, "a stop after the attach began is a failed verdict, not a refusal")
}

// A table lock the session cannot confirm was never taken, so the failed
// verdict says nothing was created and that a rerun stops the same way,
// rather than the resume detail of a stop after earlier steps committed.
func TestOnlineAttachFailureVerdictSaysTheLockWasNeverTaken(t *testing.T) {
	st, err := statement.ParseOne(eventsAttach2026)
	require.NoError(t, err)

	v := onlineAttachFailureVerdict(st, fmt.Errorf("attach: %w", dbconn.ErrSessionStartHidden))
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
	assert.Equal(t, sessionStartHiddenDetail("online attach"), v.Detail)

	other := onlineAttachFailureVerdict(st, errors.New("connection reset"))
	assert.Equal(t, "the online attach stopped before it attached the table; what earlier steps gave the table stays, "+
		"so run the same statement again to resume from it", other.Detail)
}

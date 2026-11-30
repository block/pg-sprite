package verdict

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lock_holder is part of the verdict contract a host reads to name the
// session that held the table: its keys are pinned here, durations in
// nanoseconds as the progress report's lock_holder_wait carries them, and
// what pg_stat_activity did not show is absent rather than empty.
func TestLockHolderJSONKeys(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "budget-lock-exceeded",
		Statement: "ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint",
		Table:     "app.orders",
		LockHolder: &LockHolder{
			PID:             4123,
			Table:           "app.orders",
			Held:            20 * time.Second,
			State:           "idle in transaction",
			ApplicationName: "reporting",
			TransactionAge:  62 * time.Second,
			QueryAge:        61 * time.Second,
		},
	}
	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"pid":                float64(4123),
		"table":              "app.orders",
		"held_ns":            float64(20 * time.Second),
		"state":              "idle in transaction",
		"application_name":   "reporting",
		"transaction_age_ns": float64(62 * time.Second),
		"query_age_ns":       float64(61 * time.Second),
	}, got["lock_holder"])

	var decoded Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, v.LockHolder, decoded.LockHolder, "the holder round-trips")

	// A session the connected role cannot see is named by its backend and
	// table alone.
	v.LockHolder = &LockHolder{PID: 4123, Table: "app.orders", Held: 20 * time.Second}
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"pid":     float64(4123),
		"table":   "app.orders",
		"held_ns": float64(20 * time.Second),
	}, got["lock_holder"])
}

// A verdict that did not end on a lingering holder carries no lock_holder
// key at all.
func TestLockHolderJSONOmittedWithoutAHolder(t *testing.T) {
	js, err := Verdict{Outcome: OutcomeFailed, Code: "budget-lock-exceeded", Statement: "ALTER TABLE t ADD COLUMN x int"}.JSON()
	require.NoError(t, err)
	assert.NotContains(t, js, "lock_holder")
}

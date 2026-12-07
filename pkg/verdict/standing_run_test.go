package verdict

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// standing_run is part of the verdict contract a host warns on: its keys
// and hold tokens are pinned here, a live run's slot and publication
// present, and a run that blocked writes naming neither key rather than
// empty strings.
func TestStandingRunJSONKeys(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeRefused,
		Reason:    ReasonCopyAndSwapRefused,
		Statement: "ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint",
		Table:     "public.orders",
		StandingRun: &StandingRun{
			Shadow:      `"public"."_pgsprite_c74da4a21f58f903_new"`,
			Hold:        StandingHoldSlot,
			Slot:        "pgsprite_a725d037",
			Publication: `"pgsprite_a725d037"`,
			Phase:       "verifying",
		},
	}
	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"shadow":      `"public"."_pgsprite_c74da4a21f58f903_new"`,
		"hold":        "slot",
		"slot":        "pgsprite_a725d037",
		"publication": `"pgsprite_a725d037"`,
		"phase":       "verifying",
	}, got["standing_run"])

	var decoded Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, v.StandingRun, decoded.StandingRun, "the standing run round-trips")

	v.StandingRun = &StandingRun{
		Shadow: `"public"."_pgsprite_c74da4a21f58f903_new"`,
		Hold:   StandingHoldWriteFence,
		Phase:  "copying",
	}
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"shadow": `"public"."_pgsprite_c74da4a21f58f903_new"`,
		"hold":   "write-fence",
		"phase":  "copying",
	}, got["standing_run"])
}

// A verdict that names no stopped run carries no standing_run key at all.
func TestStandingRunJSONOmittedWithoutAStoppedRun(t *testing.T) {
	js, err := Verdict{Outcome: OutcomeRefused, Reason: ReasonCopyAndSwapRefused, Statement: "ALTER TABLE t ALTER COLUMN c TYPE bigint"}.JSON()
	require.NoError(t, err)
	assert.NotContains(t, js, "standing_run")
}

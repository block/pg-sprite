package verdict

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partitioned_index_fault is part of the verdict contract an adapter routes a
// partitioned index build's data fault on: its keys are pinned here,
// resumable present when false, and a partition the run could not place the
// index on is absent rather than empty.
func TestPartitionedIndexFaultJSONKeys(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "data-fault",
		Statement: "CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)",
		Table:     "billing.orders",
		PartitionedIndexFault: &PartitionedIndexFault{
			Index:     `"billing"."orders_id_uq_p16397"`,
			Partition: `"billing"."orders_2026_02"`,
			Resumable: true,
		},
	}
	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"index":     `"billing"."orders_id_uq_p16397"`,
		"partition": `"billing"."orders_2026_02"`,
		"resumable": true,
		"unwound":   false,
	}, got["partitioned_index_fault"])

	var decoded Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, v.PartitionedIndexFault, decoded.PartitionedIndexFault, "the fault round-trips")

	// An invalid index the run could not prove its own is named alone.
	v.PartitionedIndexFault = &PartitionedIndexFault{Index: `"billing"."orders_id_uq_p16397"`}
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"index":     `"billing"."orders_id_uq_p16397"`,
		"resumable": false,
		"unwound":   false,
	}, got["partitioned_index_fault"])

	// A unique build that could not remove its parent's index names it.
	v.PartitionedIndexFault = &PartitionedIndexFault{
		Index:     `"billing"."orders_id_uq_p16397"`,
		Partition: `"billing"."orders_2026_02"`,
		Resumable: true,
		Remaining: []string{`"billing"."orders_id_uq"`},
	}
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"index":     `"billing"."orders_id_uq_p16397"`,
		"partition": `"billing"."orders_2026_02"`,
		"resumable": true,
		"unwound":   false,
		"remaining": []any{`"billing"."orders_id_uq"`},
	}, got["partitioned_index_fault"])
}

// A verdict that is not a partitioned index build's data fault carries no
// partitioned_index_fault key at all.
func TestPartitionedIndexFaultJSONOmittedWithoutAFault(t *testing.T) {
	js, err := Verdict{Outcome: OutcomeFailed, Code: "data-fault", Statement: "ALTER TABLE t ALTER COLUMN c TYPE int"}.JSON()
	require.NoError(t, err)
	assert.NotContains(t, js, "partitioned_index_fault")
}

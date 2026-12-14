package verdict

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partitioned_index_cleanup is part of the verdict contract a host reads to
// find the indexes a stopped partitioned build removed and left: its keys
// are pinned here, each leftover carries its index, table, and drop, and
// what the build did not report is absent rather than empty or false.
func TestPartitionedIndexCleanupJSONKeys(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "cancelled-by-caller",
		Statement: "CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)",
		Table:     "billing.orders",
		PartitionedIndexCleanup: &PartitionedIndexCleanup{
			Removed: []string{`"billing"."orders_id_uq"`},
			Remaining: []PartitionedIndexLeftover{{
				Index: `"billing"."orders_2026_q1_id_uq"`,
				Table: `"billing"."orders_2026_q1"`,
				Drop:  `DROP INDEX "billing"."orders_2026_q1_id_uq"`,
			}},
		},
	}
	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"removed": []any{`"billing"."orders_id_uq"`},
		"remaining": []any{map[string]any{
			"index": `"billing"."orders_2026_q1_id_uq"`,
			"table": `"billing"."orders_2026_q1"`,
			"drop":  `DROP INDEX "billing"."orders_2026_q1_id_uq"`,
		}},
	}, got["partitioned_index_cleanup"])
	assert.NotContains(t, got, "partitioned_index_fault", "a stop is not a data fault")

	var decoded Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, v.PartitionedIndexCleanup, decoded.PartitionedIndexCleanup, "the cleanup round-trips")

	// A lost lock drops nothing; a failed read-back says the list may name
	// an index already gone.
	v.Code = "invariant-violation"
	v.PartitionedIndexCleanup = &PartitionedIndexCleanup{
		Remaining: []PartitionedIndexLeftover{{
			Index: `"billing"."orders_id_uq_p16397"`,
			Table: `"billing"."orders_2026_02"`,
			Drop:  `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`,
		}},
		Unverified: true,
	}
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"remaining": []any{map[string]any{
			"index": `"billing"."orders_id_uq_p16397"`,
			"table": `"billing"."orders_2026_02"`,
			"drop":  `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`,
		}},
		"unverified": true,
	}, got["partitioned_index_cleanup"])

	// Every other verdict carries no key at all.
	v.PartitionedIndexCleanup = nil
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.NotContains(t, got, "partitioned_index_cleanup")
}

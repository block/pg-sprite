package verdict

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partitioned_index_lock_lost is part of the verdict contract a host reads to
// find the indexes a partitioned build left when its table lock was lost:
// its keys are pinned here, each leftover carries its index, table, and
// drop, partitioned marks an ON ONLY index, and unverified is absent unless
// the read-back failed.
func TestPartitionedIndexLockLostJSONKeys(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "invariant-violation",
		Statement: "CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)",
		Table:     "billing.orders",
		PartitionedIndexLockLost: &PartitionedIndexLockLost{
			Remaining: []PartitionedIndexLeftover{{
				Index:       `"billing"."orders_id_uq"`,
				Table:       `"billing"."orders"`,
				Partitioned: true,
				Drop:        `DROP INDEX "billing"."orders_id_uq"`,
			}, {
				Index: `"billing"."orders_id_uq_p16397"`,
				Table: `"billing"."orders_2026_02"`,
				Drop:  `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`,
			}},
		},
	}
	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"remaining": []any{map[string]any{
			"index":       `"billing"."orders_id_uq"`,
			"table":       `"billing"."orders"`,
			"partitioned": true,
			"drop":        `DROP INDEX "billing"."orders_id_uq"`,
		}, map[string]any{
			"index": `"billing"."orders_id_uq_p16397"`,
			"table": `"billing"."orders_2026_02"`,
			"drop":  `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`,
		}},
	}, got["partitioned_index_lock_lost"])

	var decoded Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, v.PartitionedIndexLockLost, decoded.PartitionedIndexLockLost, "the field round-trips")

	v.PartitionedIndexLockLost.Unverified = true
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	field, ok := got["partitioned_index_lock_lost"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, field["unverified"])

	v.PartitionedIndexLockLost = nil
	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.NotContains(t, got, "partitioned_index_lock_lost")
}

package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// On a column where a side is MINVALUE or MAXVALUE, the server orders
// MINVALUE below any value and MAXVALUE above it. A lower side that ranks
// above or level with the upper side is an empty range, refused; one that
// ranks below is in order.
func TestCheckRangeKindOrderRanksMinValueBelowValuesBelowMaxValue(t *testing.T) {
	const (
		minv = statement.BoundMinValue
		val  = statement.BoundValue
		maxv = statement.BoundMaxValue
	)
	for _, tc := range []struct {
		name         string
		lower, upper statement.BoundDatumKind
	}{
		{"MINVALUE to a value", minv, val},
		{"a value to MAXVALUE", val, maxv},
		{"MINVALUE to MAXVALUE", minv, maxv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.NoError(t, checkRangeKindOrder(1, tc.lower, tc.upper))
		})
	}
	for _, tc := range []struct {
		name         string
		lower, upper statement.BoundDatumKind
	}{
		{"MAXVALUE to MINVALUE", maxv, minv},
		{"a value to MINVALUE", val, minv},
		{"MAXVALUE to a value", maxv, val},
		{"MINVALUE to MINVALUE", minv, minv},
		{"MAXVALUE to MAXVALUE", maxv, maxv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRangeKindOrder(1, tc.lower, tc.upper)
			require.ErrorIs(t, err, errAttachBoundUnprovable)
			assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
		})
	}
}

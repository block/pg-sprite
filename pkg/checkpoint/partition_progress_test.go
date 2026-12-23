package checkpoint

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/copier"
)

// Progress a resume could not read back unambiguously is refused before it
// is written: an unnamed partition, a name jsonb cannot hold, a partition
// listed twice, a partition verified before its whole key space landed,
// or a table-wide watermark beside the partitions' own.
func TestValidatePartitionProgressRefusesAmbiguousProgress(t *testing.T) {
	cases := map[string]struct {
		progress  []PartitionProgress
		watermark copier.Watermark
	}{
		"empty partition name": {
			progress: []PartitionProgress{{Partition: ""}},
		},
		"NUL in partition name": {
			progress: []PartitionProgress{{Partition: "orders\x00low"}},
		},
		"partition listed twice": {
			progress: []PartitionProgress{
				{Partition: "orders_low", Watermark: copier.NewWatermark(10)},
				{Partition: "orders_low"},
			},
		},
		"partition verified with nothing landed": {
			progress: []PartitionProgress{{Partition: "orders_high", Verified: true}},
		},
		"partition verified before its whole key space landed": {
			progress: []PartitionProgress{{Partition: "orders_low", Watermark: copier.NewWatermark(5), Verified: true}},
		},
		"table-wide watermark beside partition progress": {
			progress:  []PartitionProgress{{Partition: "orders_low"}},
			watermark: copier.NewWatermark(1000),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, validatePartitionProgress(tc.progress, tc.watermark), ErrInvalidCheckpoint)
		})
	}
}

// A plain table's checkpoint carries no partition progress, and its
// table-wide watermark stays valid beside the empty list.
func TestValidatePartitionProgressAcceptsAPlainTable(t *testing.T) {
	assert.NoError(t, validatePartitionProgress(nil, copier.NewWatermark(1000)))
}

// No progress is a NULL column, and a NULL column is no progress.
func TestPartitionProgressColumnIsNullWithoutProgress(t *testing.T) {
	column, err := partitionProgressColumn(nil)
	require.NoError(t, err)
	assert.Nil(t, column)
	progress, err := decodePartitionProgress(nil, copier.Watermark{})
	require.NoError(t, err)
	assert.Nil(t, progress)
}

// The column keeps each partition's frontier, its verified flag, and the
// order the run lists the partitions in. A partition with nothing landed
// is a JSON null, not 0, which is a frontier of its own, and the largest
// key survives the round trip whole.
func TestPartitionProgressRoundTripsThroughTheColumn(t *testing.T) {
	progress := []PartitionProgress{
		{Partition: "orders_low", Watermark: copier.NewWatermark(1000)},
		{Partition: "orders_zero", Watermark: copier.NewWatermark(0)},
		{Partition: "orders_high"},
		{Partition: "orders_max", Watermark: copier.NewWatermark(math.MaxInt64), Verified: true},
	}
	column, err := partitionProgressColumn(progress)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"partition": "orders_low", "watermark": 1000, "verified": false},
		{"partition": "orders_zero", "watermark": 0, "verified": false},
		{"partition": "orders_high", "watermark": null, "verified": false},
		{"partition": "orders_max", "watermark": 9223372036854775807, "verified": true}
	]`, string(column))

	got, err := decodePartitionProgress(column, copier.Watermark{})
	require.NoError(t, err)
	assert.Equal(t, progress, got)
}

// A stored value Save could not have written is an invariant violation,
// not a resume point.
func TestDecodePartitionProgressRefusesAValueSaveCannotWrite(t *testing.T) {
	cases := map[string]string{
		"not an array":                 `{"partition": "orders_low"}`,
		"watermark not a number":       `[{"partition": "orders_low", "watermark": "1000", "verified": false}]`,
		"unnamed partition":            `[{"partition": "", "watermark": null, "verified": false}]`,
		"partition listed twice":       `[{"partition": "orders_low", "watermark": 5, "verified": false}, {"partition": "orders_low", "watermark": null, "verified": false}]`,
		"verified with nothing landed": `[{"partition": "orders_high", "watermark": null, "verified": true}]`,
	}
	for name, column := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := decodePartitionProgress([]byte(column), copier.Watermark{})
			assert.ErrorIs(t, err, ErrInvariantViolation)
		})
	}
}

// Progress stored beside a table-wide watermark in the same row is two
// frontiers for one run, which Save never writes, so reading it back is an
// invariant violation however well formed the progress is on its own.
func TestDecodePartitionProgressRefusesProgressBesideTheRowsWatermark(t *testing.T) {
	_, err := decodePartitionProgress([]byte(`[{"partition": "orders_low", "watermark": 5, "verified": false}]`), copier.NewWatermark(1000))
	assert.ErrorIs(t, err, ErrInvariantViolation)
}

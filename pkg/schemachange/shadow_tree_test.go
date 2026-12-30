package schemachange

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A refusal over a few partitions names each one and what it carries, in
// the order given, then the remedy.
func TestPartitionLocalDetailNamesEveryPartitionOfASmallTree(t *testing.T) {
	detail := partitionLocalDetail("app", []partitionLocal{
		{partition: "orders_low", carries: []string{"CHECK constraint orders_low_positive", "index orders_low_region"}},
		{partition: "orders_rest", carries: []string{"storage parameters"}},
	})

	assert.Equal(t, "partition app.orders_low has CHECK constraint orders_low_positive, index orders_low_region; "+
		"partition app.orders_rest has storage parameters; "+
		"a shadow partition has only what its parent gives it, "+
		"so give the root what the partitions carry, or remove it from them, then run the schema change again", detail)
}

// A tree attached from standalone tables can refuse thousands of
// partitions at once; the detail names the first five and counts the rest,
// so a host renders it in one short line.
func TestPartitionLocalDetailCountsThePartitionsPastTheFirstFive(t *testing.T) {
	locals := make([]partitionLocal, 400)
	for i := range locals {
		locals[i] = partitionLocal{partition: fmt.Sprintf("ev_%d", i), carries: []string{fmt.Sprintf("CHECK constraint ev_%d_range", i)}}
	}

	detail := partitionLocalDetail("app", locals)

	assert.Equal(t, "partition app.ev_0 has CHECK constraint ev_0_range; "+
		"partition app.ev_1 has CHECK constraint ev_1_range; "+
		"partition app.ev_2 has CHECK constraint ev_2_range; "+
		"partition app.ev_3 has CHECK constraint ev_3_range; "+
		"partition app.ev_4 has CHECK constraint ev_4_range; "+
		"and 395 more partitions; "+
		"a shadow partition has only what its parent gives it, "+
		"so give the root what the partitions carry, or remove it from them, then run the schema change again", detail)
}

// Exactly five partitions are all named, with no count of more.
func TestPartitionLocalDetailNamesExactlyFivePartitionsWithoutACount(t *testing.T) {
	locals := make([]partitionLocal, 5)
	for i := range locals {
		locals[i] = partitionLocal{partition: fmt.Sprintf("p%d", i), carries: []string{"a comment on it or a column"}}
	}

	detail := partitionLocalDetail("app", locals)

	assert.NotContains(t, detail, "more partitions")
	assert.Contains(t, detail, "partition app.p4 has a comment on it or a column; a shadow partition")
}

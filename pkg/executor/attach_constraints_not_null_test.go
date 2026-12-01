package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The helper's expression, and the name derived from it, are what a rerun
// finds a stopped run's helper by, so they depend on the column list alone:
// the columns already NOT NULL are kept, a composite column is left out, and
// one column keeps its own IS NOT NULL, the older release's one-column helper.
func TestAttachNotNullHelperDerivesFromTheColumns(t *testing.T) {
	table := attachTable{oid: 7, schema: "s", name: "t"}
	columns := []attachColumn{
		{printed: "id"},
		{printed: `"Carrier Code"`, notNull: true},
		{printed: "p", rowType: true, notNull: true},
		{printed: "shipped"},
	}

	helper, covered := attachNotNullHelper(table, columns)
	require.True(t, covered)
	assert.Equal(t, `((id IS NOT NULL) AND ("Carrier Code" IS NOT NULL) AND (shipped IS NOT NULL))`, helper.expr,
		"the composite column is left out, the already NOT NULL one is kept")
	assert.LessOrEqual(t, len(helper.name()), 63, "the name fits the server's identifier limit")

	one, covered := attachNotNullHelper(table, columns[:1])
	require.True(t, covered)
	assert.Equal(t, "(id IS NOT NULL)", one.expr, "one column keeps the older release's helper")

	_, covered = attachNotNullHelper(table, columns[2:3])
	assert.False(t, covered, "only a composite column: nothing to prove")
}

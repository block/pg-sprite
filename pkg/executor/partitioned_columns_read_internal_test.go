package executor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The read folds rows in the requested order: found columns append until the
// first missing one, which is recorded by name, and every row after it is
// ignored, whether found or missing.
func TestColumnsReadFoldsInOrderAndStopsAtTheFirstMissingColumn(t *testing.T) {
	var r columnsRead[int16]
	r.fold("a", true, 3)
	r.fold("b", false, 0)
	r.fold("c", true, 7)
	r.fold("d", false, 0)

	assert.Equal(t, columnsRead[int16]{columns: []int16{3}, lacksColumn: true, missing: "b"}, r)
}

// An empty name is a name like any other, so it can be the missing column;
// lacksColumn, not the name, says a column is missing.
func TestColumnsReadRecordsAnEmptyNameAsMissing(t *testing.T) {
	var r columnsRead[int16]
	r.fold("", false, 0)

	assert.Equal(t, columnsRead[int16]{lacksColumn: true}, r)
}

// A name too long for the batched read is missing only from a relation that
// has every name before it; an earlier missing column stays the one named.
func TestColumnsReadLackTooLongKeepsAnEarlierMissingColumn(t *testing.T) {
	long := strings.Repeat("c", maxIdentifierBytes+1)

	r := columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: "nope"}
	r.lackTooLong(long)
	assert.Equal(t, "nope", r.missing)

	r = columnsRead[int16]{columns: []int16{1}}
	r.lackTooLong(long)
	assert.Equal(t, columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: long}, r)
}

// Each build's errors name its own constraint: a missing column is refused
// with the single-relation read's wording, and a relation the read did not
// cover fails closed as an invariant violation.
func TestColumnsReadErrorsNameTheConstraint(t *testing.T) {
	n := partitionNode{oid: 1, schema: "app", name: "events"}
	lacking := columnsRead[int16]{lacksColumn: true, missing: "x"}

	_, err := lacking.of(n, columnsForKey)
	require.EqualError(t, err, `table app.events has no column "x" for the key`)

	_, err = lacking.of(n, columnsForForeignKey)
	require.EqualError(t, err, `table app.events has no column "x" for the foreign key`)

	_, err = columnsRead[int16]{}.of(n, columnsForKey)
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "the key columns of app.events were not read")

	_, err = columnsRead[int16]{}.of(n, columnsForForeignKey)
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), "the foreign key columns of app.events were not read")

	columns, err := columnsRead[int16]{columns: []int16{2, 1}}.of(n, columnsForKey)
	require.NoError(t, err)
	assert.Equal(t, []int16{2, 1}, columns, "the columns keep the requested order")
}

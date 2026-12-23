package executor

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A refusal of a table removal ends with the removal's own outcome, and
// never with the other one's: a drop says nothing was dropped, a
// quarantine says nothing was moved.
func TestDropTableErrorNamesTheRemovalThatDidNotHappen(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		want    error
		outcome removal
		said    string
		notSaid string
	}{
		{"drop, missing table", sqlstateUndefinedTable, ErrTableNotFound, tableDropped, "nothing was dropped", "nothing was moved"},
		{"drop, missing schema", sqlstateInvalidSchemaName, ErrTableNotFound, tableDropped, "nothing was dropped", "nothing was moved"},
		{"drop, dependents", sqlstateDependentObjectsStillExist, ErrDroppedTableHasDependents, tableDropped, "nothing was dropped", "nothing was moved"},
		{"quarantine, missing table", sqlstateUndefinedTable, ErrTableNotFound, tableMoved, "nothing was moved", "nothing was dropped"},
		{"quarantine, missing schema", sqlstateInvalidSchemaName, ErrTableNotFound, tableMoved, "nothing was moved", "nothing was dropped"},
		{"quarantine, dependents", sqlstateDependentObjectsStillExist, ErrDroppedTableHasDependents, tableMoved, "nothing was moved", "nothing was dropped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := dropTableError(&pgconn.PgError{Code: tc.code, Message: "boom"}, Budget{}, tc.outcome, "step")
			require.ErrorIs(t, err, tc.want)
			assert.ErrorContains(t, err, tc.said)
			assert.NotContains(t, err.Error(), tc.notSaid)
		})
	}

	// Any other server error names what failed and claims no outcome.
	err := dropTableError(&pgconn.PgError{Code: "XX000", Message: "boom"}, Budget{}, tableMoved, "step")
	assert.NotContains(t, err.Error(), "nothing was")
}

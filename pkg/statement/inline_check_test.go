package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// An unnamed inline CHECK comes apart into one statement that adds the
// column without it and the check NOT VALID, under the name PostgreSQL gives
// it — the table and the one column its expression reads — and then its
// validation. The DEFAULT and NOT NULL stay on the column.
func TestSplitInlineChecksNamesAnUnnamedCheckAsTheServerDoes(t *testing.T) {
	split, err := statement.SplitInlineChecks(`ALTER TABLE public.tickets
    ADD COLUMN status text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'reviewed'))`,
		statement.ConstraintNaming{})
	require.NoError(t, err)
	assert.Equal(t, statement.InlineCheckSplit{
		AddColumnAndChecks: "ALTER TABLE public.tickets ADD COLUMN status text NOT NULL DEFAULT 'new', " +
			"ADD CONSTRAINT tickets_status_check CHECK (status IN ('new', 'reviewed')) NOT VALID",
		Validate:    []string{"ALTER TABLE public.tickets VALIDATE CONSTRAINT tickets_status_check"},
		Constraints: []string{"tickets_status_check"},
	}, split)
}

// A named check keeps its name. Two unnamed checks on one column are named
// in declaration order, the second moving on to the next pass number, and a
// check whose expression reads another column too is named after the table
// alone, as the server names them.
func TestSplitInlineChecksNamesEachCheckInOrder(t *testing.T) {
	split, err := statement.SplitInlineChecks(`ALTER TABLE tickets
    ADD COLUMN priority int
        CONSTRAINT tickets_priority_positive CHECK (priority > 0)
        CHECK (priority < 10)
        CHECK (priority <> 5)
        CHECK (priority <= severity)`,
		statement.ConstraintNaming{
			Columns: map[string]bool{"id": true, "severity": true},
			Taken:   map[string]bool{"tickets_check": true},
		})
	require.NoError(t, err)
	assert.Equal(t, "ALTER TABLE tickets ADD COLUMN priority int, "+
		"ADD CONSTRAINT tickets_priority_positive CHECK (priority > 0) NOT VALID, "+
		"ADD CONSTRAINT tickets_priority_check CHECK (priority < 10) NOT VALID, "+
		"ADD CONSTRAINT tickets_priority_check1 CHECK (priority <> 5) NOT VALID, "+
		"ADD CONSTRAINT tickets_check1 CHECK (priority <= severity) NOT VALID",
		split.AddColumnAndChecks)
	assert.Equal(t, []string{
		"tickets_priority_positive",
		"tickets_priority_check",
		"tickets_priority_check1",
		"tickets_check1",
	}, split.Constraints)
	assert.Equal(t, []string{
		"ALTER TABLE tickets VALIDATE CONSTRAINT tickets_priority_positive",
		"ALTER TABLE tickets VALIDATE CONSTRAINT tickets_priority_check",
		"ALTER TABLE tickets VALIDATE CONSTRAINT tickets_priority_check1",
		"ALTER TABLE tickets VALIDATE CONSTRAINT tickets_check1",
	}, split.Validate)
}

// A column that shares its table's name still names its check after both:
// the server reads the expression's one column, not the table.
func TestSplitInlineChecksNamesACheckOnAColumnNamedLikeItsTable(t *testing.T) {
	split, err := statement.SplitInlineChecks("ALTER TABLE c ADD COLUMN c int DEFAULT 1 CHECK (c > 0)",
		statement.ConstraintNaming{Columns: map[string]bool{"id": true}})
	require.NoError(t, err)
	assert.Equal(t, []string{"c_c_check"}, split.Constraints)
	assert.Equal(t, "ALTER TABLE c ADD COLUMN c int DEFAULT 1, ADD CONSTRAINT c_c_check CHECK (c > 0) NOT VALID",
		split.AddColumnAndChecks)
}

// Every shape the split does not carry is refused, so the planner offers no
// sequence for it: inline UNIQUE, PRIMARY KEY, and REFERENCES need an index
// build or another table's lock, NO INHERIT keeps the check off the
// children, DEFERRABLE is a clause the server rejects on a check, IF NOT
// EXISTS would add the check to a column already there, two checks under
// one name fail as submitted, and a statement with another command or no
// inline check is not this shape.
func TestSplitInlineChecksRefusesOtherShapes(t *testing.T) {
	for _, sql := range []string{
		"ALTER TABLE t ADD COLUMN code int UNIQUE CHECK (code > 0)",
		"ALTER TABLE t ADD COLUMN code int PRIMARY KEY",
		"ALTER TABLE t ADD COLUMN parent_id int REFERENCES parents (id) CHECK (parent_id > 0)",
		"ALTER TABLE t ADD COLUMN code int CHECK (code > 0) NO INHERIT",
		"ALTER TABLE t ADD COLUMN code int CHECK (code > 0) DEFERRABLE",
		"ALTER TABLE t ADD COLUMN IF NOT EXISTS code int CHECK (code > 0)",
		"ALTER TABLE t ADD COLUMN code int CHECK (code > 0) CONSTRAINT t_code_check CHECK (code < 9)",
		"ALTER TABLE t ADD COLUMN code int CHECK (code > 0), ADD COLUMN note text",
		"ALTER TABLE t ADD COLUMN code int DEFAULT 0",
		"ALTER TABLE t ADD CONSTRAINT c CHECK (code > 0)",
	} {
		_, err := statement.SplitInlineChecks(sql, statement.ConstraintNaming{})
		assert.ErrorIs(t, err, statement.ErrInlineCheckNotSplittable, sql)
	}
}

package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each SET DEFAULT and ADD CONSTRAINT ... CHECK becomes its own probe on
// the probe table, in statement order, carrying the column it sets or the
// name the CHECK is given. DROP DEFAULT, other constraints, and other
// subcommands get none.
func TestExpressionProbes(t *testing.T) {
	probes, err := ExpressionProbes(
		"ALTER TABLE app.t ALTER COLUMN a SET DEFAULT now(), "+
			"ADD CONSTRAINT a_recent CHECK (a > '2000-01-01') NOT VALID, "+
			"ADD CHECK (b > 0), "+
			"ALTER COLUMN b DROP DEFAULT, "+
			"ADD CONSTRAINT fk FOREIGN KEY (b) REFERENCES app.u (id) NOT VALID, "+
			"ALTER COLUMN c TYPE text",
		"pg_temp", "probe")
	require.NoError(t, err)
	assert.Equal(t, []ExpressionProbe{
		{Column: "a", SQL: "ALTER TABLE pg_temp.probe ALTER COLUMN a SET DEFAULT now()"},
		{Constraint: "a_recent", SQL: "ALTER TABLE pg_temp.probe ADD CONSTRAINT a_recent CHECK (a > '2000-01-01') NOT VALID"},
		{SQL: "ALTER TABLE pg_temp.probe ADD CHECK (b > 0)"},
	}, probes)
}

// A statement other than ALTER TABLE has no expression probes.
func TestExpressionProbesRefusesAnotherStatement(t *testing.T) {
	_, err := ExpressionProbes("CREATE INDEX i ON t (a)", "pg_temp", "probe")
	assert.ErrorIs(t, err, ErrNotAlterTable)
}

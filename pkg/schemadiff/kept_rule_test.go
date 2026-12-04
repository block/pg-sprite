package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A CHECK or foreign key the file declares again under another name with the
// same definition is a rename: the plan adds the new constraint before it
// drops the old one, and the drop names the constraint that keeps the rule,
// so a reviewer reads that every row stays checked.
func TestDiffNamesWhatKeepsADroppedRule(t *testing.T) {
	t.Run("a foreign key renamed", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_id_fk", Def: "FOREIGN KEY (id) REFERENCES accounts(id)", ForeignKey: true})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_fkey", Def: "FOREIGN KEY (id) REFERENCES accounts(id)", ForeignKey: true})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		drop, at := dropOf(t, changes, "events_id_fk")
		assert.True(t, drop.Destructive)
		assert.Equal(t, "events_id_fkey", drop.RuleKeptBy)
		assert.Equal(t, len(changes)-1, at, "the old key is dropped after the new one is in place: %v", sqls(changes))
	})

	t.Run("a check constraint renamed", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_id_check", Def: "CHECK ((id > 0))"})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_positive", Def: "CHECK ((id > 0))"})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		drop, _ := dropOf(t, changes, "events_id_check")
		assert.Equal(t, "events_id_positive", drop.RuleKeptBy)
	})
}

// A drop is not credited to a constraint with another definition. A twin the
// live table already holds with the same definition keeps the rule.
func TestDiffCreditsADroppedRuleOnlyToTheSameRule(t *testing.T) {
	t.Run("a check constraint renamed and changed", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints, Constraint{Name: "events_id_check", Def: "CHECK ((id > 0))"})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_positive", Def: "CHECK ((id > 1))"})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		drop, _ := dropOf(t, changes, "events_id_check")
		assert.Empty(t, drop.RuleKeptBy)
	})

	t.Run("a duplicate check dropped beside its live twin", func(t *testing.T) {
		live, desired := base(), base()
		live.Constraints = append(live.Constraints,
			Constraint{Name: "events_id_check", Def: "CHECK ((id > 0))"},
			Constraint{Name: "events_id_positive", Def: "CHECK ((id > 0))"})
		desired.Constraints = append(desired.Constraints, Constraint{Name: "events_id_positive", Def: "CHECK ((id > 0))"})
		changes, err := Diff("public", live, desired)
		require.NoError(t, err)
		drop, _ := dropOf(t, changes, "events_id_check")
		assert.Equal(t, "events_id_positive", drop.RuleKeptBy, "the live twin checks every row against the same rule")
	})
}

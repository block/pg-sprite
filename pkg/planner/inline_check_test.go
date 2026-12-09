package planner_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
)

// An ADD COLUMN with a constant default and an unnamed inline CHECK
// validates the check under the ADD COLUMN's ACCESS EXCLUSIVE lock, so the
// decision is safer-idiom and its safer sequence adds the column alone, the
// check NOT VALID, and then validates it online. The check takes the name
// the server would give it on this table: tickets_status_check is already
// used in the schema, so the next pass number. The column step is the
// catalog-only fast default the server proved; the check's NOT VALID step
// is not proven, because the expression proof does not cover an inline
// check.
func TestClassifyAddColumnWithInlineCheckSplitsIt(t *testing.T) {
	d := classifyWithFacts(t, `ALTER TABLE public.tickets
    ADD COLUMN status text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'reviewed'))`,
		planner.Facts{
			ColumnTypes:     map[string]string{"id": "bigint"},
			ConstraintNames: map[string]bool{"tickets_status_check": true},
			AddColumnProofs: map[string]statement.AddColumnProof{"status": statement.AddColumnInPlace},
		})
	assert.Equal(t, planner.RouteNative, d.Route)
	assert.Equal(t, planner.ReasonSaferIdiom, d.Reason)
	assert.False(t, d.ProvenCatalogOnly, "the submitted form validates every row")
	assert.Equal(t, []string{
		"ALTER TABLE public.tickets ADD COLUMN status text NOT NULL DEFAULT 'new'",
		"ALTER TABLE public.tickets ADD CONSTRAINT tickets_status_check1 CHECK (status IN ('new', 'reviewed')) NOT VALID",
		"ALTER TABLE public.tickets VALIDATE CONSTRAINT tickets_status_check1",
	}, d.SaferSQL)
	assert.Equal(t, planner.ExecutionAutocommit, d.SaferSQLExecution)
	assert.Equal(t, []string{"ALTER TABLE public.tickets ADD COLUMN status text NOT NULL DEFAULT 'new'"}, d.CatalogOnlySteps)
}

// A named inline check keeps its name in both of its steps. Offline, with
// no proof run, the column step is not marked catalog-only.
func TestClassifyAddColumnWithNamedInlineCheckKeepsItsName(t *testing.T) {
	plan, err := planner.Classify("ALTER TABLE tickets ADD COLUMN priority int CONSTRAINT tickets_priority_range CHECK (priority BETWEEN 1 AND 5)", planner.Facts{})
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 1)
	assert.Equal(t, []string{
		"ALTER TABLE tickets ADD COLUMN priority int",
		"ALTER TABLE tickets ADD CONSTRAINT tickets_priority_range CHECK (priority BETWEEN 1 AND 5) NOT VALID",
		"ALTER TABLE tickets VALIDATE CONSTRAINT tickets_priority_range",
	}, plan.Decisions[0].SaferSQL)
	assert.Empty(t, plan.Decisions[0].CatalogOnlySteps, "no proof was run, so the column step is not proven")
}

// The shapes the split does not carry stay safer-idiom with no sequence,
// which the router refuses as rewrite-required: an inline UNIQUE, PRIMARY
// KEY, or REFERENCES needs an index build or another table's lock, NO
// INHERIT keeps the check off the children, IF NOT EXISTS adds no check to
// a column already there while the split would, and a statement with a
// second operation gets no partial rewrite.
func TestClassifyAddColumnWithOtherInlineConstraintsCarriesNoSequence(t *testing.T) {
	for _, sql := range []string{
		"ALTER TABLE tickets ADD COLUMN code int UNIQUE",
		"ALTER TABLE tickets ADD COLUMN code int PRIMARY KEY",
		"ALTER TABLE tickets ADD COLUMN owner_id bigint REFERENCES owners (id)",
		"ALTER TABLE tickets ADD COLUMN code int CHECK (code > 0) UNIQUE",
		"ALTER TABLE tickets ADD COLUMN code int CHECK (code > 0) NO INHERIT",
		"ALTER TABLE tickets ADD COLUMN IF NOT EXISTS code int CHECK (code > 0)",
	} {
		d := classifyWithFacts(t, sql, planner.Facts{})
		assert.Equal(t, planner.ReasonSaferIdiom, d.Reason, sql)
		assert.Empty(t, d.SaferSQL, sql)
	}

	plan, err := planner.Classify("ALTER TABLE tickets ADD COLUMN code int CHECK (code > 0), ADD COLUMN note text", planner.Facts{})
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 2)
	assert.Equal(t, planner.ReasonSaferIdiom, plan.Decisions[0].Reason)
	assert.Empty(t, plan.Decisions[0].SaferSQL, "a multi-operation statement gets no partial rewrite")
}

// A column that would not add online without its check gets no split: the
// add routes to copy-and-swap for its volatile default, check or not.
func TestClassifyAddColumnWithInlineCheckOnARewritingColumnIsNotSplit(t *testing.T) {
	d := classifyWithFacts(t, "ALTER TABLE tickets ADD COLUMN token uuid DEFAULT gen_random_uuid() CHECK (token IS NOT NULL)",
		planner.Facts{AddColumnProofs: map[string]statement.AddColumnProof{"token": statement.AddColumnDefaultRewrites}})
	assert.Equal(t, planner.RouteCopyAndSwap, d.Route)
	assert.Equal(t, planner.ReasonVolatileDefault, d.Reason)
	assert.Empty(t, d.SaferSQL)
}

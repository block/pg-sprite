package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// routedAddColumn classifies and routes sql as migrate does, with the
// add-column proofs the probes returned.
func routedAddColumn(t *testing.T, sql string, proofs map[string]statement.AddColumnProof) (statement.Statement, router.Statement) {
	t.Helper()
	p, err := planner.Classify(sql, planner.Facts{AddColumnProofs: proofs})
	require.NoError(t, err)
	routed := router.Route([]planner.Plan{p})
	require.Len(t, routed.Statements, 1)
	require.Equal(t, router.DispositionUnavailable, routed.Statements[0].Disposition)
	st, err := statement.ParseOne(sql)
	require.NoError(t, err)
	return st, routed.Statements[0]
}

// A column add routed off the native path only because its probe met
// another session's lock is still the backend-unavailable refusal, but
// it carries the add-column-probe-locked cause and the environmental
// class, so an orchestrator retries it without reading the detail, and
// its detail says the rewrite is unproven and to plan again once the
// lock is released, not that PostgreSQL would rewrite the table.
func TestBackendUnavailableVerdictForAnUnprovenAddColumnSaysToPlanAgain(t *testing.T) {
	st, rs := routedAddColumn(t, `ALTER TABLE app.accounts ADD COLUMN note text DEFAULT 'none'`,
		map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})

	v := backendUnavailableVerdict(st, rs)

	assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)
	assert.Equal(t, verdict.CauseAddColumnProbeLocked, v.Cause)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	r, err := v.Refusal()
	require.NoError(t, err, "the verdict's refusal fields are the registry's")
	assert.Equal(t, addColumnProbeLockedRefusal(), r)
	assert.Contains(t, v.Detail, "could not prove")
	assert.Contains(t, v.Detail, "plan the change again once the lock is released")
	assert.NotContains(t, v.Detail, "PostgreSQL would rewrite the table")
}

// A column add the probe proved rewrites the table keeps the rewrite
// detail and the capability-boundary refusal with no cause: planning
// again would not change the answer.
func TestBackendUnavailableVerdictForAProvenRewriteSaysItRewrites(t *testing.T) {
	st, rs := routedAddColumn(t, `ALTER TABLE app.accounts ADD COLUMN created timestamptz DEFAULT clock_timestamp()`,
		map[string]statement.AddColumnProof{"created": statement.AddColumnDefaultRewrites})

	v := backendUnavailableVerdict(st, rs)

	assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)
	assert.Equal(t, verdict.CauseNone, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Contains(t, v.Detail, "PostgreSQL would rewrite the table")
	assert.NotContains(t, v.Detail, "plan the change again")
}

// An unproven add beside an operation that rewrites the table whatever
// the probe proves keeps the rewrite detail and the capability-boundary
// refusal with no cause, since planning again would still refuse the
// statement.
func TestBackendUnavailableVerdictForAnUnprovenAddBesideARewriteSaysItRewrites(t *testing.T) {
	st, rs := routedAddColumn(t, `ALTER TABLE app.accounts
		ADD COLUMN note text DEFAULT 'none',
		ADD COLUMN total bigint GENERATED ALWAYS AS (1) STORED`,
		map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})

	v := backendUnavailableVerdict(st, rs)

	assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)
	assert.Equal(t, verdict.CauseNone, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Contains(t, v.Detail, "PostgreSQL would rewrite the table")
	assert.NotContains(t, v.Detail, "plan the change again")
}

// A rewrite-required verdict's detail states the steps its guidance names,
// in the suggest report's wording, and ends in the guidance code for the
// operator to look up.
func TestManualPathStatesTheStepsItsGuidanceNames(t *testing.T) {
	split := manualPath(suggest.GuidanceSplitStatement)
	assert.Contains(t, split, "submit each operation as its own single-operation statement")

	key := manualPath(suggest.GuidanceUniqueIndexThenConstraint)
	assert.Contains(t, key, "CREATE UNIQUE INDEX CONCURRENTLY")
	assert.Contains(t, key, "ADD CONSTRAINT ... USING INDEX")
	assert.Contains(t, key, "(guidance unique-index-then-constraint)")
	assert.NotContains(t, key, "single-operation statement", "the statement already is one")

	other := manualPath(suggest.GuidanceAddColumnThenConstraint)
	assert.Equal(t, suggest.ManualPath(suggest.GuidanceAddColumnThenConstraint)+" (guidance add-column-then-constraint)", other)
}

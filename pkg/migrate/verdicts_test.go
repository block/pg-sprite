package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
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

// The probe gives no proof for an ADD COLUMN IF NOT EXISTS of a column the
// table already has, so the add is unverified without having met a lock.
// Planning again changes nothing for it, so the refusal carries no retry
// cause.
func TestBackendUnavailableVerdictForAnUnprobedAddCarriesNoRetryCause(t *testing.T) {
	st, rs := routedAddColumn(t, `ALTER TABLE app.accounts ADD COLUMN IF NOT EXISTS created timestamptz DEFAULT clock_timestamp()`,
		map[string]statement.AddColumnProof{})

	v := backendUnavailableVerdict(st, rs)

	assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)
	assert.Equal(t, verdict.CauseNone, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.NotContains(t, v.Detail, "plan the change again")
}

// One add met a lock and another was never probed: the unprobed add stays
// off the native path however often the statement is planned, so the
// statement carries no retry cause.
func TestBackendUnavailableVerdictForALockedAddBesideAnUnprobedAddCarriesNoRetryCause(t *testing.T) {
	st, rs := routedAddColumn(t, `ALTER TABLE app.accounts
		ADD COLUMN note text DEFAULT 'none',
		ADD COLUMN IF NOT EXISTS created timestamptz DEFAULT clock_timestamp()`,
		map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})

	v := backendUnavailableVerdict(st, rs)

	assert.Equal(t, verdict.CauseNone, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
}

// A desired-state plan reaches the same unproven add through the same
// probe, so its whole-plan refusal carries the same cause and class as the
// one-statement door's.
func TestDesiredRefusalOfALockedAddCarriesTheRetryCause(t *testing.T) {
	sql := `ALTER TABLE app.accounts ADD COLUMN note text DEFAULT 'none'`
	_, rs := routedAddColumn(t, sql, map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})

	r, detail := statementRefusal(0, plan.Statement{SQL: sql, Disposition: rs.Disposition, Decisions: rs.Decisions})

	assert.Equal(t, verdict.CauseAddColumnProbeLocked, r.Cause())
	assert.Equal(t, verdict.ClassEnvironmental, r.Class())
	assert.Contains(t, detail, "plan the change again once the lock is released")
}

// A desired-state plan whose first refused statement is a locked add and
// whose later statement blocks the table carries no retry cause: planning
// again once the lock is released would still meet the blocking statement,
// so the refusal goes to the operator.
func TestDesiredRefusalOfALockedAddBeforeABlockingStatementCarriesNoRetryCause(t *testing.T) {
	sql := `ALTER TABLE app.accounts ADD COLUMN note text DEFAULT 'none'`
	_, rs := routedAddColumn(t, sql, map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})
	report := plan.Report{Statements: []plan.Statement{
		{SQL: sql, Disposition: rs.Disposition, Decisions: rs.Decisions},
		{SQL: `ALTER TABLE app.accounts ALTER COLUMN id TYPE text`, Disposition: router.DispositionRewriteRequired},
	}}

	r, detail, blocked := firstPlanRefusal(report, func(plan.Statement) bool { return false })

	require.True(t, blocked)
	assert.Equal(t, verdict.ReasonBackendUnavailable, r.Reason(), "the first refused statement still names the refusal")
	assert.Equal(t, verdict.CauseNone, r.Cause())
	assert.Equal(t, verdict.ClassCapabilityBoundary, r.Class())
	assert.Contains(t, detail, "planned statement 1 (")
}

// A desired-state plan whose every refused statement is a locked add keeps
// the retry cause: releasing the lock clears each of them.
func TestDesiredRefusalOfTwoLockedAddsCarriesTheRetryCause(t *testing.T) {
	first := `ALTER TABLE app.accounts ADD COLUMN note text DEFAULT 'none'`
	_, rs1 := routedAddColumn(t, first, map[string]statement.AddColumnProof{"note": statement.AddColumnUnproven})
	second := `ALTER TABLE app.accounts ADD COLUMN tag text DEFAULT 'none'`
	_, rs2 := routedAddColumn(t, second, map[string]statement.AddColumnProof{"tag": statement.AddColumnUnproven})
	report := plan.Report{Statements: []plan.Statement{
		{SQL: first, Disposition: rs1.Disposition, Decisions: rs1.Decisions},
		{SQL: second, Disposition: rs2.Disposition, Decisions: rs2.Decisions},
	}}

	r, _, blocked := firstPlanRefusal(report, func(plan.Statement) bool { return false })

	require.True(t, blocked)
	assert.Equal(t, verdict.CauseAddColumnProbeLocked, r.Cause())
	assert.Equal(t, verdict.ClassEnvironmental, r.Class())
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

// A CREATE SEQUENCE the engine does not run as a plain create is refused
// for the direct operator, and the refusal names what kept it out, so the
// operator can drop the form or fix the value.
func TestGateNamesWhyACreateSequenceIsNotAPlainCreate(t *testing.T) {
	st, err := statement.ParseOne("CREATE SEQUENCE s MINVALUE 10 START 1")
	require.NoError(t, err)
	v, refused := Gate(st)
	require.True(t, refused)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, "pg-sprite runs a CREATE SEQUENCE only as a plain create, and this one is not "+
		"(unsupported sequence option: START 1 must be between MINVALUE 10 and MAXVALUE 9223372036854775807); "+
		"drop the form or fix the value to run it here, or run it directly against the database", v.Detail)
}

// A verdict the gate reaches for a commented statement, which names it by
// the blanked text, discloses the removal and names the statement as
// submitted without its comment, so no verdict shows the spaces the comment
// left. A DETACH ... FINALIZE shows why this is not the deparsed form: the
// deparser cannot reprint it. A statement without comments is left as it
// was.
func TestDiscloseCommentsRemovedNamesTheStatementWithoutTheCommentsSpaces(t *testing.T) {
	commented, err := statement.ParseOneRemovingComments(`ALTER TABLE public.p
    -- the detach was interrupted
    DETACH PARTITION public.p1 FINALIZE`)
	require.NoError(t, err)
	gated, refused := Gate(commented)
	require.True(t, refused)
	v := DiscloseCommentsRemoved(commented, gated)
	assert.True(t, v.CommentsRemoved)
	assert.Equal(t, "ALTER TABLE public.p DETACH PARTITION public.p1 FINALIZE", v.Statement)

	const plainSQL = `ALTER TABLE public.p DETACH PARTITION public.p1 FINALIZE`
	plain, err := statement.ParseOneRemovingComments(plainSQL)
	require.NoError(t, err)
	gated, refused = Gate(plain)
	require.True(t, refused)
	v = DiscloseCommentsRemoved(plain, gated)
	assert.False(t, v.CommentsRemoved)
	assert.Equal(t, plainSQL, v.Statement)
}

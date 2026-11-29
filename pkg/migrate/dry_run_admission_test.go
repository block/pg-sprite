package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

func parseStatement(t *testing.T, sql string) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne(sql)
	require.NoError(t, err)
	return st
}

// DETACH PARTITION is substituted to its concurrent form, which the sequence
// executor runs, so the routed step's shape admits it; whether the table's
// DEFAULT partition rules it out is the catalog's half of the admission.
func TestAdmitRoutedStepsAdmitsConcurrentDetach(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE billing.invoices DETACH PARTITION billing.invoices_2024")

	v, refused, err := AdmitRoutedSteps(st, "billing", []string{
		"ALTER TABLE billing.invoices DETACH PARTITION billing.invoices_2024 CONCURRENTLY",
	})

	require.NoError(t, err)
	assert.False(t, refused)
	assert.Empty(t, v.Outcome)
}

// DETACH PARTITION ... FINALIZE is refused at the gate: the deparser
// reprints it as a detach of a partition whose name ends in "finalize".
func TestGateRefusesDetachFinalize(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE billing.invoices DETACH PARTITION billing.invoices_2024 FINALIZE")

	v, refused := Gate(st)

	require.True(t, refused)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
}

// An unnamed index build is refused whether or not the table is qualified:
// the name check precedes the qualification check in the build admission.
func TestAdmitRoutedStepsRefusesUnnamedIndexBuild(t *testing.T) {
	st := parseStatement(t, "CREATE INDEX ON invoices (amount)")

	v, refused, err := AdmitRoutedSteps(st, "billing", []string{"CREATE INDEX CONCURRENTLY ON invoices (amount)"})

	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, "billing.invoices", v.Table, "an unqualified target is reported in the schema it resolved to")
	assert.Equal(t, "CREATE INDEX ON billing.invoices USING btree (amount)", v.Statement,
		"the statement is the apply's: qualified and re-emitted by the deparser")
}

// An unqualified statement cannot be admitted, or its refusal reported,
// without the schema its table resolved to.
func TestAdmitRoutedStepsNeedsTheResolvedSchemaForAnUnqualifiedTarget(t *testing.T) {
	st := parseStatement(t, "CREATE INDEX ON invoices (amount)")

	_, refused, err := AdmitRoutedSteps(st, "", []string{"CREATE INDEX CONCURRENTLY ON invoices (amount)"})

	require.ErrorIs(t, err, errAdmissionSchemaUnknown)
	assert.False(t, refused)
}

// An unqualified copy-and-swap target cannot be read from the catalog
// without the schema the plan resolved it to, so the partition check
// returns an error before it reads anything and decides nothing.
func TestAdmitCopySwapPartitioningNeedsTheResolvedSchemaForAnUnqualifiedTarget(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE events ALTER COLUMN note TYPE varchar(10)")

	_, refused, err := AdmitCopySwapPartitioning(t.Context(), nil, st, "")

	require.ErrorIs(t, err, errAdmissionSchemaUnknown)
	assert.False(t, refused)
}

// The closed-route gate the dry run and the run share refuses a statement
// the router sends to copy-and-swap while the route is closed, unless the
// route is opened or Force sends it native. A statement that resumes a
// stopped copy-and-swap run goes back to the route however it routes now,
// so it is refused while the route is closed whatever its routing, and
// Force does not lift that: the resume returns to its route.
func TestRefusesClosedCopySwapTruthTable(t *testing.T) {
	cs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	native := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendNative}
	open := Options{CopySwap: CopySwapOptions{Enabled: true}}

	assert.True(t, refusesClosedCopySwap(cs, false, Options{}), "routed to the closed route")
	assert.False(t, refusesClosedCopySwap(cs, false, open), "route opened")
	assert.False(t, refusesClosedCopySwap(cs, false, Options{Force: "s.t"}), "forced native")
	assert.False(t, refusesClosedCopySwap(native, false, Options{}), "a native statement is not the route's")
	assert.True(t, refusesClosedCopySwap(native, true, Options{}), "a resume goes back to the closed route however it routes now")
	assert.False(t, refusesClosedCopySwap(native, true, open), "a resume under the opened route")
	assert.True(t, refusesClosedCopySwap(cs, true, Options{Force: "s.t"}), "a resume ignores Force: it returns to its route")
}

// An unqualified target cannot be read for a stopped run without the
// schema the plan resolved it to, so the route gate returns an error
// before it reads anything and decides nothing.
func TestAdmitCopySwapRouteNeedsTheResolvedSchemaForAnUnqualifiedTarget(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE orders ALTER COLUMN qty TYPE bigint")
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}

	_, refused, err := AdmitCopySwapRoute(t.Context(), nil, st, "", "orders", rs, Options{})

	require.ErrorIs(t, err, errAdmissionSchemaUnknown)
	assert.False(t, refused)
}

// IF NOT EXISTS is a permanent design refusal, so it keeps its by-design class.
func TestAdmitRoutedStepsKeepsTheIfNotExistsClass(t *testing.T) {
	st := parseStatement(t, "CREATE INDEX IF NOT EXISTS invoices_amount_idx ON billing.invoices (amount)")

	v, refused, err := AdmitRoutedSteps(st, "billing", []string{
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS invoices_amount_idx ON billing.invoices (amount)",
	})

	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, verdict.ClassByDesign, v.Class)
}

// The apply resolves an unqualified table before its executor admits the
// steps, so a named index build on one must not be refused for lacking a
// schema qualification.
func TestAdmitRoutedStepsAdmitsNamedIndexBuildOnUnqualifiedTable(t *testing.T) {
	st := parseStatement(t, "CREATE INDEX invoices_amount_idx ON invoices (amount)")

	_, refused, err := AdmitRoutedSteps(st, "billing", []string{
		"CREATE INDEX CONCURRENTLY invoices_amount_idx ON invoices (amount)",
	})

	require.NoError(t, err)
	assert.False(t, refused)
}

func TestAdmitRoutedStepsAdmitsAnOrdinaryAlter(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE billing.invoices ADD COLUMN note text")

	_, refused, err := AdmitRoutedSteps(st, "billing", []string{"ALTER TABLE billing.invoices ADD COLUMN note text"})

	require.NoError(t, err)
	assert.False(t, refused)
}

// A failure outside the refusal contract is an operational error, exactly as
// it is where the apply runs admission: nothing is reported as a refusal.
func TestAdmitRoutedStepsReturnsNonRefusalFailuresAsErrors(t *testing.T) {
	st := parseStatement(t, "ALTER TABLE billing.invoices ADD COLUMN note text")

	_, refused, err := AdmitRoutedSteps(st, "billing", nil)

	require.Error(t, err)
	assert.False(t, refused)
}

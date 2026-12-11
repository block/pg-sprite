package migrate

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Copy-and-swap admission reads the database only for a plan that routes a
// statement through the backend: a wholly native plan is admitted without
// a connection at all; a routed plan under a policy that keeps the route
// closed is refused whole, as a capability boundary, before any read; and
// a routed plan whose caller opened the route but never wired its
// connection stops before any read with the sentinel, so a library caller
// can tell its own missing wiring from a fact about the table.
func TestAdmitCopySwap(t *testing.T) {
	t.Run("a native plan is admitted without a read", func(t *testing.T) {
		report := plan.Report{Schema: "billing", Table: "orders", Statements: []plan.Statement{
			{SQL: "ALTER TABLE billing.orders ADD COLUMN note text", Backend: router.BackendNative},
		}}
		stopped, admitted, err := admitCopySwap(t.Context(), nil, report, Options{})
		require.NoError(t, err)
		assert.True(t, admitted)
		assert.Zero(t, stopped)
	})

	t.Run("a routed plan under the closed route is refused whole", func(t *testing.T) {
		report := plan.Report{Schema: "billing", Table: "orders", Statements: []plan.Statement{
			{SQL: "ALTER TABLE billing.orders ADD COLUMN note text", Backend: router.BackendNative},
			{SQL: "ALTER TABLE billing.orders ALTER COLUMN id TYPE bigint", Backend: router.BackendCopyAndSwap},
		}}
		refused, admitted, err := admitCopySwap(t.Context(), nil, report, Options{})
		require.NoError(t, err, "a closed route is a refusal, not a wiring error")
		assert.False(t, admitted)
		assert.Equal(t, verdict.OutcomeRefused, refused.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, refused.Reason)
		assert.Equal(t, verdict.ClassCapabilityBoundary, refused.Class)
		assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, refused.Cause, "the result carries the gate's cause, as the statement verdict would")
		assert.Empty(t, refused.Verdicts, "no statement was attempted, not even the native one planned first")
		assert.Equal(t, report, refused.Plan)
		assert.Contains(t, refused.Detail, "planned statement 2 (ALTER TABLE billing.orders ALTER COLUMN id TYPE bigint)")
		assert.Contains(t, refused.Detail, "nothing was executed")
	})

	t.Run("a routed plan without the connection stops with the sentinel", func(t *testing.T) {
		report := plan.Report{Schema: "billing", Table: "orders", Statements: []plan.Statement{
			{SQL: "ALTER TABLE billing.orders ADD COLUMN note text", Backend: router.BackendNative},
			{SQL: "ALTER TABLE billing.orders ALTER COLUMN id TYPE bigint", Backend: router.BackendCopyAndSwap},
		}}
		opts := Options{CopySwap: CopySwapOptions{Enabled: true}}
		stopped, admitted, err := admitCopySwap(t.Context(), nil, report, opts)
		require.ErrorIs(t, err, ErrCopySwapConnectionRequired)
		assert.False(t, admitted)
		assert.Equal(t, verdict.OutcomeFailed, stopped.Outcome)
		assert.Empty(t, stopped.Verdicts, "no statement was attempted")
		assert.Equal(t, report, stopped.Plan)
		assert.Contains(t, stopped.Detail, "planned statement 2 of 2")
		assert.Contains(t, stopped.Detail, "nothing was executed")
	})
}

// A desired-state dry run's copy-and-swap admission reads the database only
// where the run's does: a wholly native plan is admitted without a read,
// and a routed plan under a policy that keeps the route closed is refused
// whole, with the run's result, before the preflight reads anything.
func TestAdmitPlanCopySwapPreflightReadsNothingTheRunDoesNotRead(t *testing.T) {
	t.Run("a native plan is admitted without a read", func(t *testing.T) {
		report := plan.Report{Schema: "billing", Table: "orders", Statements: []plan.Statement{
			{SQL: "ALTER TABLE billing.orders ADD COLUMN note text", Backend: router.BackendNative},
		}}
		refused, admitted, err := AdmitPlanCopySwapPreflight(t.Context(), nil, report, StoppedRun{}, Options{})
		require.NoError(t, err)
		assert.True(t, admitted)
		assert.Zero(t, refused)
	})

	t.Run("a routed plan under the closed route is refused as the run refuses it", func(t *testing.T) {
		report := plan.Report{Schema: "billing", Table: "orders", Statements: []plan.Statement{
			{SQL: "ALTER TABLE billing.orders ADD COLUMN note text", Backend: router.BackendNative},
			{SQL: "ALTER TABLE billing.orders ALTER COLUMN id TYPE bigint", Backend: router.BackendCopyAndSwap},
		}}
		dryRun, admitted, err := AdmitPlanCopySwapPreflight(t.Context(), nil, report, StoppedRun{}, Options{})
		require.NoError(t, err)
		assert.False(t, admitted)
		run, _, err := admitCopySwap(t.Context(), nil, report, Options{})
		require.NoError(t, err)
		assert.Equal(t, run, dryRun)
		assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, dryRun.Cause)
	})
}

// ledgerRetype is a plan whose one statement the router sends to
// copy-and-swap, for the shape refusal tests below.
func ledgerRetype() plan.Report {
	return plan.Report{Schema: "billing", Table: "ledger", Statements: []plan.Statement{
		{SQL: "ALTER TABLE billing.ledger ALTER COLUMN amount TYPE bigint", Backend: router.BackendCopyAndSwap},
	}}
}

// A whole-plan shape refusal lists every shape cause the table has, each
// under the class its own cause declares, while the result's own class and
// cause are the first cause's. A NOTHING replica identity behind a
// capability boundary is environmental in the list and leaves the result a
// capability boundary.
func TestRefuseCopySwapPlanListsEveryShapeCause(t *testing.T) {
	shapeErr := &preflight.UnsupportedCopySwapShapeError{
		Cause:  preflight.CopySwapCauseForceRLS,
		Detail: "the table has FORCE ROW LEVEL SECURITY",
		Causes: []preflight.CopySwapShapeCause{
			{Cause: preflight.CopySwapCauseForceRLS, Detail: "the table has FORCE ROW LEVEL SECURITY", NextStep: "make this change another way"},
			{Cause: preflight.CopySwapCauseReplicaIdentity, Detail: "replica identity is NOTHING", NextStep: "set REPLICA IDENTITY DEFAULT"},
		},
	}
	wrapped := fmt.Errorf("preflight: %w", shapeErr)
	r, detail, err := classifyCopySwapPreflight(wrapped)
	require.NoError(t, err)

	got, err := refuseCopySwapPlan(ledgerRetype(), 0, wrapped, r, detail)

	require.NoError(t, err)
	assert.Equal(t, verdict.ClassCapabilityBoundary, got.Class)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseForceRLS), got.Cause)
	assert.Equal(t, []verdict.RefusalCause{
		{Cause: verdict.Cause(preflight.CopySwapCauseForceRLS), Class: verdict.ClassCapabilityBoundary,
			Detail: "the table has FORCE ROW LEVEL SECURITY", NextStep: "make this change another way"},
		{Cause: verdict.Cause(preflight.CopySwapCauseReplicaIdentity), Class: verdict.ClassEnvironmental,
			Detail: "replica identity is NOTHING", NextStep: "set REPLICA IDENTITY DEFAULT"},
	}, got.Causes)
}

// A shape refusal that lists a cause outside the closed set cannot be
// classified, so the whole-plan refusal stops fail-closed instead of
// refusing on the causes it can classify.
func TestRefuseCopySwapPlanFailsClosedOnAnUnclassifiedCause(t *testing.T) {
	shapeErr := &preflight.UnsupportedCopySwapShapeError{
		Cause:  preflight.CopySwapCauseUnlogged,
		Detail: "the table is UNLOGGED",
		Causes: []preflight.CopySwapShapeCause{{Cause: preflight.CopySwapCauseUnlogged}, {Cause: "not-a-cause"}},
	}
	r, detail, err := classifyCopySwapPreflight(shapeErr)
	require.NoError(t, err)

	got, err := refuseCopySwapPlan(ledgerRetype(), 0, shapeErr, r, detail)

	require.ErrorIs(t, err, executor.ErrInvariantViolation)
	assert.Zero(t, got)
}

// A refusal that is not about the table's shape — the environment check —
// lists no causes, as on the imperative verdict.
func TestRefuseCopySwapPlanListsNothingForANonShapeRefusal(t *testing.T) {
	envErr := &preflight.CopySwapEnvironmentError{Cause: preflight.CopySwapCauseDiskHeadroom, Detail: "free disk is below the shadow's estimate"}
	r, detail, err := classifyCopySwapPreflight(envErr)
	require.NoError(t, err)

	got, err := refuseCopySwapPlan(ledgerRetype(), 0, envErr, r, detail)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, got.Outcome)
	assert.Empty(t, got.Causes)
}

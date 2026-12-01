package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// triggersShapeRefusal is the shape refusal of a table with a trigger, the
// verdict the advisories are added to.
func triggersShapeRefusal() verdict.Verdict {
	return verdict.Verdict{
		Outcome: verdict.OutcomeRefused,
		Cause:   verdict.Cause(preflight.CopySwapCauseTriggers),
		Class:   verdict.ClassCapabilityBoundary,
		Detail:  "the table has a trigger",
		Causes: []verdict.RefusalCause{{
			Cause: verdict.Cause(preflight.CopySwapCauseTriggers),
			Class: verdict.ClassCapabilityBoundary,
		}},
	}
}

// An advisory is appended after the shape causes under the class its cause
// declares, marked advisory, with the preview note ending its next step;
// the verdict's own cause and class stay the shape cause's.
func TestWithCopySwapEnvironmentPreviewAppendsAdvisories(t *testing.T) {
	got, err := withCopySwapEnvironmentPreview(triggersShapeRefusal(), []preflight.CopySwapEnvironmentAdvisory{{
		Cause:    preflight.CopySwapCauseLogicalDecodingUnavailable,
		Setting:  preflight.CopySwapSettingWALLevel,
		Detail:   "wal_level is replica",
		NextStep: "set wal_level = logical",
	}}, copySwapOfflineRemedy)
	require.NoError(t, err)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), got.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, got.Class)
	assert.Equal(t, []verdict.RefusalCause{
		{Cause: verdict.Cause(preflight.CopySwapCauseTriggers), Class: verdict.ClassCapabilityBoundary},
		{
			Cause:    verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable),
			Class:    verdict.ClassEnvironmental,
			Detail:   "wal_level is replica",
			NextStep: "set wal_level = logical, " + copySwapOfflineRemedy + "; " + copySwapPreviewNote,
			Advisory: true,
		},
	}, got.Causes)
}

// A cause outside the closed set fails closed rather than being listed
// under a guessed class.
func TestWithCopySwapEnvironmentPreviewFailsClosedOnAnUnclassifiedCause(t *testing.T) {
	_, err := withCopySwapEnvironmentPreview(triggersShapeRefusal(), []preflight.CopySwapEnvironmentAdvisory{{
		Cause: preflight.CopySwapRefusalCause("copy-and-swap-not-a-cause"),
	}}, copySwapOfflineRemedy)
	require.ErrorIs(t, err, executor.ErrInvariantViolation)
}

// Only a shape refusal is previewed: an environment refusal already is the
// environment check's answer, so the nil pool is never read and the
// verdict lists no causes.
func TestCopySwapRunPreflightVerdictPreviewsOnlyAShapeRefusal(t *testing.T) {
	envErr := &preflight.CopySwapEnvironmentError{
		Cause:  preflight.CopySwapCauseLogicalDecodingUnavailable,
		Detail: "wal_level is replica",
	}
	v, err := copySwapRunPreflightVerdict(t.Context(), nil, parseCopySwapStatement(t), CopySwapOptions{}, envErr)
	require.NoError(t, err)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable), v.Cause)
	assert.Empty(t, v.Causes)
}

// The shape refusal is decided before the preview reads the server, so a
// preview read that fails keeps the refusal, with its shape causes and no
// advisory, instead of replacing it with an error. The pool's context is
// cancelled, so the read fails without reaching any server.
func TestCopySwapRunPreflightVerdictKeepsTheShapeRefusalWhenThePreviewCannotRead(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://pgsprite@127.0.0.1:1/none")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	shapeErr := &preflight.UnsupportedCopySwapShapeError{
		Cause:  preflight.CopySwapCauseTriggers,
		Detail: "the table has a trigger",
		Causes: []preflight.CopySwapShapeCause{
			{Cause: preflight.CopySwapCauseTriggers, Detail: "the table has a trigger", NextStep: "drop the trigger"},
		},
	}

	v, err := copySwapRunPreflightVerdict(ctx, pool, parseCopySwapStatement(t), CopySwapOptions{}, shapeErr)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), v.Cause)
	assert.Equal(t, []verdict.RefusalCause{{
		Cause:    verdict.Cause(preflight.CopySwapCauseTriggers),
		Class:    verdict.ClassCapabilityBoundary,
		Detail:   "the table has a trigger",
		NextStep: "drop the trigger",
	}}, v.Causes)
}

// The dry run's preview of an unqualified target needs the schema the
// statement resolved to; without it the slot name would be derived from an
// empty schema, so it is refused before anything is read.
func TestPreviewCopySwapEnvironmentNeedsTheResolvedSchemaForAnUnqualifiedTarget(t *testing.T) {
	st, err := statement.ParseOne("ALTER TABLE orders ALTER COLUMN id TYPE bigint")
	require.NoError(t, err)
	_, err = PreviewCopySwapEnvironment(t.Context(), nil, st, "", triggersShapeRefusal(), false)
	require.ErrorIs(t, err, errAdmissionSchemaUnknown)
}

// A desired-state plan refused for its shape keeps that refusal when the
// preview cannot read the server: the result's cause and shape causes stand,
// no advisory is added, and the detail says the preview could not be read
// and still ends in the plan refusal's "nothing was executed". The pool's
// context is cancelled, so the read fails without reaching any server.
func TestPreviewCopySwapRunPlanKeepsTheShapeRefusalWhenThePreviewCannotRead(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://pgsprite@127.0.0.1:1/none")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	shapeErr := &preflight.UnsupportedCopySwapShapeError{
		Cause:  preflight.CopySwapCauseTriggers,
		Detail: "the table has a trigger",
		Causes: []preflight.CopySwapShapeCause{
			{Cause: preflight.CopySwapCauseTriggers, Detail: "the table has a trigger", NextStep: "drop the trigger"},
		},
	}
	r, detail, err := classifyCopySwapPreflight(shapeErr)
	require.NoError(t, err)
	refusal, err := refuseCopySwapPlan(ledgerRetype(), 0, shapeErr, r, detail)
	require.NoError(t, err)

	got, err := previewCopySwapRunPlan(ctx, pool, refusal, ledgerRetype(), 0, detail, true)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, got.Outcome)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), got.Cause)
	assert.Equal(t, []verdict.RefusalCause{{
		Cause:    verdict.Cause(preflight.CopySwapCauseTriggers),
		Class:    verdict.ClassCapabilityBoundary,
		Detail:   "the table has a trigger",
		NextStep: "drop the trigger",
	}}, got.Causes)
	assert.Contains(t, got.Detail, "the preview of the environment check could not be read")
	assert.True(t, strings.HasSuffix(got.Detail, "; nothing was executed"), got.Detail)
}

// A refusal that is not for the table's shape lists no causes, so it is
// returned as it is and the nil pool is never read.
func TestPreviewCopySwapRunPlanPreviewsNothingForANonShapeRefusal(t *testing.T) {
	envErr := &preflight.CopySwapEnvironmentError{
		Cause:  preflight.CopySwapCauseDiskHeadroom,
		Detail: "free disk is below the shadow's estimate",
	}
	r, detail, err := classifyCopySwapPreflight(envErr)
	require.NoError(t, err)
	refusal, err := refuseCopySwapPlan(ledgerRetype(), 0, envErr, r, detail)
	require.NoError(t, err)

	got, err := previewCopySwapRunPlan(t.Context(), nil, refusal, ledgerRetype(), 0, detail, true)
	require.NoError(t, err)
	assert.Equal(t, refusal, got)
}

// A run that decodes no WAL needs none of the previewed facts, so a shape
// refusal is returned as it is and the nil pool is never read.
func TestPreviewCopySwapRunPlanPreviewsNothingForARunThatDecodesNoWAL(t *testing.T) {
	shapeErr := &preflight.UnsupportedCopySwapShapeError{
		Cause:  preflight.CopySwapCauseTriggers,
		Detail: "the table has a trigger",
		Causes: []preflight.CopySwapShapeCause{{Cause: preflight.CopySwapCauseTriggers, Detail: "the table has a trigger"}},
	}
	r, detail, err := classifyCopySwapPreflight(shapeErr)
	require.NoError(t, err)
	refusal, err := refuseCopySwapPlan(ledgerRetype(), 0, shapeErr, r, detail)
	require.NoError(t, err)

	got, err := previewCopySwapRunPlan(t.Context(), nil, refusal, ledgerRetype(), 0, detail, false)
	require.NoError(t, err)
	assert.Equal(t, refusal, got)
}

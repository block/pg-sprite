package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A live copy-and-swap run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped on orders is resumed by a desired-state run of
//
//	CREATE TABLE orders (
//	    id  int PRIMARY KEY,
//	    qty bigint NOT NULL
//	);
//
// whose plan's first statement is that retype: the run hands it back to
// copy-and-swap and carries on from the phase the run stopped in. The dry
// run plans the same resume, as the imperative dry run of the statement
// does: the statement carries the copy-and-swap route and backend and a
// resumes object naming the phase, the live mode, and when the run last
// saved. That holds for a run stopped while catching up and for one stopped
// at its cutover save, before its swap. The dry run writes nothing, so the
// row stays as the stopped run left it, and the fingerprint is the derived
// plan's, which the run pins.
func TestMigrateDesiredDryRunPlansTheResumeOfAStoppedCopySwapRun(t *testing.T) {
	const desired = `
		CREATE TABLE orders (
			id  int PRIMARY KEY,
			qty bigint NOT NULL
		);`
	for _, phase := range []checkpoint.Phase{checkpoint.PhaseCatchingUp, checkpoint.PhaseCutover} {
		t.Run(phase.String(), func(t *testing.T) {
			f := newDiscardFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
			stopped := f.stopRetypeAt(t, phase, false)
			require.Equal(t, "integer", f.qtyType(t), "the swap has not committed: orders keeps the source's shape")

			cmd := desiredCommand(t, f.url, f.schema, desired, "--dry-run", "--copy-and-swap", "--free-disk", "1TiB")
			var out strings.Builder
			require.NoError(t, cmd.run(t.Context(), &out), out.String())
			var report plan.Report
			require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
			assert.Equal(t, router.DispositionExecute, report.Disposition, out.String())
			require.Len(t, report.Statements, 1, out.String())
			ps := report.Statements[0]
			assert.Equal(t, planner.RouteCopyAndSwap, ps.Route, out.String())
			assert.Equal(t, router.BackendCopyAndSwap, ps.Backend, out.String())
			assert.Equal(t, router.DispositionExecute, ps.Disposition, out.String())
			assert.Empty(t, ps.ExecSQL, out.String())
			require.NotNil(t, ps.Resumes, "the dry run plans the resume the run makes: %s", out.String())
			assert.Equal(t, plan.ResumePhase(phase.String()), ps.Resumes.Phase)
			assert.Equal(t, plan.ResumeLive, ps.Resumes.Mode, "the stopped run streamed the source's writes")
			assert.True(t, stopped.UpdatedAt.Equal(ps.Resumes.LastSaved),
				"the resume names when the row was last saved: %v, row %v", ps.Resumes.LastSaved, stopped.UpdatedAt)
			assert.Equal(t, report.ComputeFingerprint(), report.Fingerprint,
				"the statement already routed to copy-and-swap, so the resume leaves the plan's identity as derived")

			row, found := f.row(t)
			require.True(t, found, "the dry run left the stopped run's row")
			assert.Equal(t, phase, row.Phase)
			assert.True(t, stopped.UpdatedAt.Equal(row.UpdatedAt), "the dry run saved nothing to the row")
		})
	}
}

// The same retype stopped by a run that blocked the table's writes
// (migrate --alter --block-writes) is not resumed by that desired-state
// run: desired-state execution takes no block-writes acknowledgement, so it
// would resume in live mode, and the run refuses the statement as
// resume-mode-mismatch before anything executes. The dry run refuses the
// plan with the run's result rather than planning a resume, and neither
// touches the stopped run's row.
func TestMigrateDesiredDryRunRefusesTheResumeOfARunThatBlockedWrites(t *testing.T) {
	const desired = `
		CREATE TABLE orders (
			id  int PRIMARY KEY,
			qty bigint NOT NULL
		);`
	f := newDiscardFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)

	desiredResult := func(args ...string) migrate.DesiredResult {
		t.Helper()
		cmd := desiredCommand(t, f.url, f.schema, desired, append(args, "--copy-and-swap", "--free-disk", "1TiB")...)
		var out strings.Builder
		require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused, out.String())
		var res migrate.DesiredResult
		require.NoError(t, json.Unmarshal([]byte(out.String()), &res), out.String())
		return res
	}
	forecast := desiredResult("--dry-run")
	assert.Equal(t, verdict.OutcomeRefused, forecast.Outcome)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), forecast.Cause, "%s: %s", forecast.Reason, forecast.Detail)

	applied := desiredResult()
	assert.Equal(t, applied, forecast, "the dry run forecasts the run's refusal")

	row, found := f.row(t)
	require.True(t, found, "neither run touched the stopped run's row")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)
	assert.True(t, stopped.UpdatedAt.Equal(row.UpdatedAt), "nothing was saved to the row")
}

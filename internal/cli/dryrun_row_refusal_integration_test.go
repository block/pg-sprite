package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here take a copy-and-swap run's command line over a table
// whose checkpoint row the run refuses to start from, add --dry-run, and
// require the dry run to forecast that refusal: the same cause and exit
// code, before the run writes anything.

// assertDryRunForecastsTheRunsRefusal checks that the dry run's verdict is
// the refusal the run gave, by the fields a host routes on. The run's
// detail also names what the stopped run holds on the source, which the
// dry run, having stopped nothing, does not, so the dry run's detail is
// contained in the run's rather than equal to it.
func assertDryRunForecastsTheRunsRefusal(t *testing.T, applied, dryRun verdict.Verdict) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, applied.Outcome, dryRun.Outcome)
	assert.Equal(t, applied.Reason, dryRun.Reason)
	assert.Equal(t, applied.Class, dryRun.Class)
	assert.Equal(t, applied.Cause, dryRun.Cause)
	assert.Equal(t, applied.Table, dryRun.Table)
	assert.NotEmpty(t, dryRun.Detail)
	assert.Contains(t, applied.Detail, dryRun.Detail)
}

// stopOrdersRetypeAfterSwap runs runOrdersRetype's offline retype of qty
// and stops it right after its swap commits (cutoverRowHold), leaving the
// row in cutover with qty already bigint.
func stopOrdersRetypeAfterSwap(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	var hold cutoverRowHold
	url, schema, pool, err := runOrdersRetype(t, hold.hook)
	require.Error(t, err, "the done save timed out on the locked row")
	hold.release(t)
	require.Equal(t, "bigint", qtyTypeInSchema(t, pool, schema), "the swap committed")
	return url, schema, pool
}

// errStopAtCutover stops a run at its cutover save, before its swap runs.
var errStopAtCutover = errors.New("stop the run at its cutover save")

// stopOrdersRetypeBeforeSwap runs runOrdersRetype's offline retype of qty
// and stops it at its cutover save, before the swap runs, leaving the row
// in cutover with qty still integer.
func stopOrdersRetypeBeforeSwap(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	url, schema, pool, err := runOrdersRetype(t, func(_ context.Context, _ *pgxpool.Pool, _ string, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseCutover {
			return errStopAtCutover
		}
		return nil
	})
	require.ErrorIs(t, err, errStopAtCutover)
	require.Equal(t, checkpoint.PhaseCutover, checkpointPhase(t, pool, schema))
	require.Equal(t, "integer", qtyTypeInSchema(t, pool, schema), "the swap never ran")
	return url, schema, pool
}

// checkpointPhase reads the phase of schema.orders' checkpoint row.
func checkpointPhase(t *testing.T, pool *pgxpool.Pool, schema string) checkpoint.Phase {
	t.Helper()
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	cp, err := store.Inspect(t.Context(), schema, "orders")
	require.NoError(t, err)
	return cp.Phase
}

// The retype
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped right after its swap committed, leaving its row in cutover. Run
// again as
//
//	migrate --copy-and-swap --block-writes S.orders --free-disk 1TiB
//	        --restart S.orders --json --alter '<the retype>'
//
// it is refused with cause restart-swap-committed and exit 2, since a
// restart cannot discard a run whose shape is already live. The same
// command line with --dry-run forecasts that refusal with the same cause
// and exit code, and neither discards the row.
func TestMigrateDryRunForecastsARestartOverACommittedSwapLikeTheRun(t *testing.T) {
	url, schema, pool := stopOrdersRetypeAfterSwap(t)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema + ".orders",
		"--free-disk", "1TiB",
		"--restart", schema + ".orders",
		"--alter", fmt.Sprintf(`
			ALTER TABLE %s.orders
				ALTER COLUMN qty TYPE bigint`, schema),
	}

	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.ErrorIs(t, err, verdict.ErrRefused, "the dry run exits 2")
	assert.Equal(t, verdict.Cause(schemachange.CauseRestartSwapCommitted), dryRun.Cause, "%s: %s", dryRun.Reason, dryRun.Detail)
	assert.Equal(t, checkpoint.PhaseCutover, checkpointPhase(t, pool, schema), "the dry run discarded nothing")

	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.ErrorIs(t, err, verdict.ErrRefused, "the run exits 2")
	assert.Equal(t, verdict.Cause(schemachange.CauseRestartSwapCommitted), applied.Cause, "%s: %s", applied.Reason, applied.Detail)
	assertDryRunForecastsTheRunsRefusal(t, applied, dryRun)
	assert.Equal(t, checkpoint.PhaseCutover, checkpointPhase(t, pool, schema), "the run discarded nothing")
}

// The same retype stopped at its cutover save instead, before its swap
// ran, so its row is in cutover while orders still has the source's
// shape: the run is back before its point of no return. Under the same
// command line the dry run plans the restart rather than forecast
// restart-swap-committed, and discards nothing; the run discards the
// stopped run and executes the retype on a shadow of its own.
func TestMigrateDryRunPlansARestartOverACutoverRowWhoseSwapNeverRanLikeTheRun(t *testing.T) {
	url, schema, pool := stopOrdersRetypeBeforeSwap(t)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema + ".orders",
		"--free-disk", "1TiB",
		"--restart", schema + ".orders",
		"--alter", fmt.Sprintf(`
			ALTER TABLE %s.orders
				ALTER COLUMN qty TYPE bigint`, schema),
	}

	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.NoError(t, err, "the dry run plans the restart: %s: %s", dryRun.Reason, dryRun.Detail)
	assert.Empty(t, dryRun.Cause, "the restart is not refused")
	assert.Equal(t, checkpoint.PhaseCutover, checkpointPhase(t, pool, schema), "the dry run discarded nothing")
	assert.Equal(t, "integer", qtyTypeInSchema(t, pool, schema), "the dry run changed nothing")

	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.NoError(t, err, "%s: %s", applied.Reason, applied.Detail)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, applied.Outcome)
	assert.Equal(t, "bigint", qtyTypeInSchema(t, pool, schema))
}

// A run of
//
//	migrate --copy-and-swap --block-writes S.orders --free-disk 1TiB --keep-old
//	        --alter 'ALTER TABLE S.orders ALTER COLUMN qty TYPE bigint'
//
// finishes and keeps its retained source under the _old name: a done row
// with its rollback window open. The next copy-and-swap of the table,
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE numeric
//
// run fresh with the same flags less --keep-old, is refused with cause
// resume-row-terminal and exit 2, since replacing the done row would leave
// that window without a row. The same command line with --dry-run
// forecasts that refusal with the same cause and exit code, and nothing
// runs.
func TestMigrateDryRunForecastsAFreshStartOverADoneRowWhoseRetainedSourceStandsLikeTheRun(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	copySwap := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema + ".orders",
		"--free-disk", "1TiB",
	}
	keep := append(append([]string{}, copySwap...),
		"--keep-old",
		"--alter", fmt.Sprintf(`
			ALTER TABLE %s.orders
				ALTER COLUMN qty TYPE bigint`, schema))
	kept, err := runVerdict(t, parseMigrateCommand(t, keep...))
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, kept.Outcome)
	require.Equal(t, checkpoint.PhaseDone, checkpointPhase(t, pool, schema))

	run := append(append([]string{}, copySwap...),
		"--alter", fmt.Sprintf(`
			ALTER TABLE %s.orders
				ALTER COLUMN qty TYPE numeric`, schema))
	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.ErrorIs(t, err, verdict.ErrRefused, "the dry run exits 2")
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), dryRun.Cause, "%s: %s", dryRun.Reason, dryRun.Detail)

	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.ErrorIs(t, err, verdict.ErrRefused, "the run exits 2")
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), applied.Cause, "%s: %s", applied.Reason, applied.Detail)
	assertDryRunForecastsTheRunsRefusal(t, applied, dryRun)
	assert.Equal(t, "bigint", qtyType(t, pool, schema), "nothing ran for the refused statement")
}

// After the same KeepOld run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// a desired file that retypes qty, through copy-and-swap, and adds label,
// natively,
//
//	CREATE TABLE orders (
//		id    bigint PRIMARY KEY,
//		qty   numeric NOT NULL,
//		label text
//	);
//
// run as migrate --desired --copy-and-swap --free-disk 1TiB is refused
// whole with cause resume-row-terminal and exit 2, before any planned
// statement runs. The same command line with --dry-run gives the same
// result and exit code, and label is not added ahead of the refused
// retype.
func TestMigrateDesiredDryRunForecastsADoneRowWhoseRetainedSourceStandsLikeTheRun(t *testing.T) {
	url, schema, pool := logicalOrdersFixture(t)
	kept, err := runVerdict(t, parseMigrateCommand(t,
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema+".orders",
		"--free-disk", "1TiB",
		"--keep-old",
		"--alter", fmt.Sprintf(`
			ALTER TABLE %s.orders
				ALTER COLUMN qty TYPE bigint`, schema)))
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, kept.Outcome)

	const desired = `
		CREATE TABLE orders (
			id    bigint PRIMARY KEY,
			qty   numeric NOT NULL,
			label text
		);`
	run := []string{"--copy-and-swap", "--free-disk", "1TiB"}
	_, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, desired, append(run, "--dry-run")...))
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), dryRun.Cause, "%s: %s", dryRun.Reason, dryRun.Detail)

	_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, desired, run...))
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), applied.Cause, "%s: %s", applied.Reason, applied.Detail)
	assert.Empty(t, applied.Verdicts, "whole-plan admission runs no statement")
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")

	var labels int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM information_schema.columns
		WHERE table_schema = $1
			AND table_name = 'orders'
			AND column_name = 'label'`, schema).Scan(&labels))
	assert.Zero(t, labels, "the native ADD COLUMN did not run ahead of the refused retype")
	assert.Equal(t, "bigint", qtyType(t, pool, schema))
}

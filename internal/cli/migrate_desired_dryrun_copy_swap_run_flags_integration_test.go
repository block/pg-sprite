package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here take a desired-state copy-and-swap run's exact command
// line, add --dry-run, and require the dry run to report what that run
// does: the run reads the route's preflight once against the live table
// before any planned statement runs, under its --free-disk and
// --slot-lag-ceiling, and so does the dry run, writing nothing.

// ordersQtyBigint is the desired file for logicalOrdersFixture's table
// that retypes qty from integer to bigint, which rewrites every row, so
// the plan's one statement routes to copy-and-swap.
const ordersQtyBigint = `CREATE TABLE orders (
 id bigint PRIMARY KEY,
 qty bigint NOT NULL
 );`

// logicalOrdersFixture is ordersFixture on a server with logical
// decoding, which a desired-state copy-and-swap needs: it always runs
// live.
func logicalOrdersFixture(t *testing.T) (url, schema string, pool *pgxpool.Pool) {
	t.Helper()
	url = testutil.StartPostgresWithSettings(t, "wal_level=logical")
	p, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(p.Close)
	schema = testutil.NewSchema(t, p)
	_, err = p.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id  bigint PRIMARY KEY,
			qty integer NOT NULL
		)`, schema))
	require.NoError(t, err)
	_, err = p.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.orders SELECT g, g %% 10 FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)
	return url, schema, p
}

// A free disk the shadow table does not fit in refuses the desired run
// at admission, whole, with cause copy-and-swap-disk-headroom and exit 2,
// before any statement runs. The same command line with --dry-run ends in
// that same result and exit code, and writes nothing.
func TestMigrateDesiredDryRunRefusesAShadowThatDoesNotFitTheFreeDiskLikeTheRun(t *testing.T) {
	url, schema, pool := logicalOrdersFixture(t)
	run := []string{"--copy-and-swap", "--free-disk", "1B"}
	before := readCopySwapFootprint(t, pool, schema)

	_, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, ordersQtyBigint, append(run, "--dry-run")...))
	assert.Equal(t, before, readCopySwapFootprint(t, pool, schema), "the dry run wrote nothing")
	_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, ordersQtyBigint, run...))

	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), dryRun.Cause)
	assert.Empty(t, dryRun.Verdicts, "whole-plan admission runs no statement")
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")
	assert.Equal(t, "integer", qtyType(t, pool, schema))
}

// A user trigger on the table is a shape copy-and-swap does not carry, so
// the desired run's admission refuses the whole plan with cause
// copy-and-swap-triggers, its causes listed. The same command line with
// --dry-run ends in that same result, causes included, and writes nothing.
func TestMigrateDesiredDryRunRefusesATableWithATriggerLikeTheRun(t *testing.T) {
	url, schema, pool := logicalOrdersFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FUNCTION %[1]s.audit_orders() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RETURN NEW;
		END $$;
		CREATE TRIGGER orders_audit
			AFTER INSERT ON %[1]s.orders
			FOR EACH ROW EXECUTE FUNCTION %[1]s.audit_orders()`, schema))
	require.NoError(t, err)
	run := []string{"--copy-and-swap", "--free-disk", "1TiB", "--slot-lag-ceiling", "2GiB", "--keep-old"}
	before := readCopySwapFootprint(t, pool, schema)

	dryWire, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, ordersQtyBigint, append(run, "--dry-run")...))
	assert.Equal(t, before, readCopySwapFootprint(t, pool, schema), "the dry run wrote nothing")
	_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, ordersQtyBigint, run...))

	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), dryRun.Cause)
	require.Len(t, dryWire.Causes, 1)
	assert.Equal(t, "copy-and-swap-triggers", dryWire.Causes[0].Cause)
	assert.Equal(t, "the table has 1 user trigger (orders_audit)", dryWire.Causes[0].Detail)
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")
	assert.Equal(t, "integer", qtyType(t, pool, schema))
}

// A table the route takes, with free disk the shadow and the slot lag
// ceiling fit in, is admitted: the desired run executes the retype through
// copy-and-swap and exits 0. The same command line with --dry-run reports
// the plan the run executes — disposition execute on the copy-and-swap
// backend — exits 0, and writes nothing: no shadow table, no write fence,
// no checkpoint row, no replication slot.
func TestMigrateDesiredDryRunWithTheCopySwapRunsFlagsReportsThatRun(t *testing.T) {
	url, schema, pool := logicalOrdersFixture(t)
	run := []string{"--copy-and-swap", "--free-disk", "1TiB", "--slot-lag-ceiling", "2GiB", "--keep-old"}
	before := readCopySwapFootprint(t, pool, schema)

	var out strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, ordersQtyBigint, append(run, "--dry-run")...).run(t.Context(), &out),
		"the dry run exits 0, as the run does")
	var preview plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview), out.String())
	assert.Equal(t, router.DispositionExecute, preview.Disposition)
	require.Len(t, preview.Statements, 1)
	assert.Equal(t, router.BackendCopyAndSwap, preview.Statements[0].Backend)

	after := readCopySwapFootprint(t, pool, schema)
	assert.Equal(t, before, after, "the dry run wrote nothing")
	assert.False(t, after.checkpointRow, "no checkpoint row")
	assert.False(t, after.slot, "no replication slot")
	assert.Zero(t, after.triggers, "no write fence")
	assert.Equal(t, "integer", qtyType(t, pool, schema))

	out.Reset()
	require.NoError(t, desiredCommand(t, url, schema, ordersQtyBigint, run...).run(t.Context(), &out),
		"the run exits 0, as its dry run did")
	var applied migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &applied), out.String())
	assert.Equal(t, verdict.OutcomeExecuted, applied.Outcome)
	require.Len(t, applied.Verdicts, 1)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, applied.Verdicts[0].Outcome)
	assert.Equal(t, "bigint", qtyType(t, pool, schema))
}

// A desired file that adds a column and retypes qty plans the add first,
// natively, and the retype second, through copy-and-swap. The run's
// admission reads the route's preflight once against the live table, and
// the dry run makes the same reading: with free disk the shadow does not
// fit in, both refuse the whole plan before the add runs. With free disk
// it fits in, the dry run previews the plan, and its text says that the
// run checks the retype's preflight again when it reaches it, against the
// table with the column already added, which the dry run cannot read.
func TestMigrateDesiredDryRunSaysALaterCopySwapIsCheckedAtRunTime(t *testing.T) {
	url, schema, pool := logicalOrdersFixture(t)
	desired := `CREATE TABLE orders (
 id bigint PRIMARY KEY,
 qty bigint NOT NULL,
 note text
 );`

	tooSmall := []string{"--copy-and-swap", "--free-disk", "1B"}
	_, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, desired, append(tooSmall, "--dry-run")...))
	_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, desired, tooSmall...))
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), dryRun.Cause)
	assert.Equal(t, applied, dryRun, "the dry run reports the admission refusal the run reports")

	fits := []string{"--copy-and-swap", "--free-disk", "1TiB", "--dry-run"}
	var out strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, desired, fits...).run(t.Context(), &out))
	var preview plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview), out.String())
	require.Len(t, preview.Statements, 2)
	assert.Equal(t, router.BackendNative, preview.Statements[0].Backend, "the add runs first")
	assert.Equal(t, router.BackendCopyAndSwap, preview.Statements[1].Backend)

	text := desiredCommand(t, url, schema, desired, fits...)
	text.JSON = false
	out.Reset()
	require.NoError(t, text.run(t.Context(), &out))
	flat := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, flat, "so the run checks this statement's preflight again at execution time, against the table they leave, which this dry run cannot read")
	assert.Equal(t, "integer", qtyType(t, pool, schema), "nothing ran")
}

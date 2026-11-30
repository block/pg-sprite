package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here take a copy-and-swap run's exact command line, add
// --dry-run, and require the dry run to report what that run does: the
// same disposition and exit code, or the same refusal verdict, with nothing
// written.

// parseMigrateCommand parses args after "migrate" through the real command
// grammar, Validate included, as the binary would.
func parseMigrateCommand(t *testing.T, args ...string) *MigrateCmd {
	t.Helper()
	c := New("test")
	k, err := kong.New(c, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse(append([]string{"migrate"}, args...))
	require.NoError(t, err, "the run's command line with --dry-run added must parse")
	return &c.Migrate
}

// copySwapFootprint is what a copy-and-swap run of schema.orders leaves in
// the database: the schema's relations (a shadow table among them), the
// triggers on orders (a write fence among them), whether a checkpoint row
// for orders exists, and whether the route's replication slot exists.
type copySwapFootprint struct {
	relations     []string
	triggers      int
	checkpointRow bool
	slot          bool
}

// readCopySwapFootprint reads the footprint of a copy-and-swap run of
// schema.orders.
func readCopySwapFootprint(t *testing.T, pool *pgxpool.Pool, schema string) copySwapFootprint {
	t.Helper()
	var f copySwapFootprint
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT array_agg(relname::text ORDER BY relname)
		FROM pg_catalog.pg_class
		WHERE relnamespace = $1::regnamespace`, schema).Scan(&f.relations))
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM pg_catalog.pg_trigger
		WHERE tgrelid = format('%I.orders', $1::text)::regclass`, schema).Scan(&f.triggers))
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	_, err = store.Inspect(t.Context(), schema, "orders")
	switch {
	case err == nil:
		f.checkpointRow = true
	case errors.Is(err, checkpoint.ErrNotFound), errors.Is(err, checkpoint.ErrTableMissing):
	default:
		require.NoError(t, err)
	}
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_database()").Scan(&database))
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_replication_slots WHERE slot_name = $1)`,
		preflight.CopySwapDecodingName(database, schema, "orders")).Scan(&f.slot))
	return f
}

// runVerdict runs cmd with --json and decodes the verdict it prints.
func runVerdict(t *testing.T, cmd *MigrateCmd) (verdict.Verdict, error) {
	t.Helper()
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v), out.String())
	return v, err
}

// The offline retype of qty to bigint, run as
//
//	migrate --copy-and-swap --block-writes S.orders --free-disk 1GiB --keep-old --json
//	        --alter 'ALTER TABLE S.orders ALTER COLUMN qty TYPE bigint'
//
// executes through copy-and-swap and exits 0. The same command line with
// --dry-run is accepted, runs the route's preflight under those flags,
// reports the plan the run executes — disposition execute on the
// copy-and-swap backend — and exits 0, and writes nothing: no shadow table,
// no write fence, no checkpoint row, no replication slot.
func TestMigrateDryRunWithAnOfflineCopySwapRunsFlagsReportsThatRun(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema + ".orders",
		"--free-disk", "1GiB",
		"--keep-old",
		"--alter", fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema),
	}
	before := readCopySwapFootprint(t, pool, schema)

	dry := parseMigrateCommand(t, append(run, "--dry-run")...)
	var out strings.Builder
	require.NoError(t, dry.run(t.Context(), &out), "the dry run exits 0, as the run does")
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteCopyAndSwap, report.Statements[0].Route)
	assert.Equal(t, router.BackendCopyAndSwap, report.Statements[0].Backend)
	assert.Equal(t, router.DispositionExecute, report.Statements[0].Disposition)

	after := readCopySwapFootprint(t, pool, schema)
	assert.Equal(t, before, after, "the dry run wrote nothing")
	assert.False(t, after.checkpointRow, "no checkpoint row")
	assert.False(t, after.slot, "no replication slot")
	assert.Zero(t, after.triggers, "no write fence")
	assert.Equal(t, "integer", qtyType(t, pool, schema))

	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.NoError(t, err, "the run exits 0, as its dry run did")
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, applied.Outcome)
	assert.Equal(t, "bigint", qtyType(t, pool, schema))
}

// A free disk the shadow table does not fit in refuses the run in the
// route's preflight, with cause copy-and-swap-disk-headroom, before it
// writes anything. The same command line with --dry-run ends in that same
// verdict and exit code.
func TestMigrateDryRunRefusesAShadowThatDoesNotFitTheFreeDiskLikeTheRun(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--block-writes", schema + ".orders",
		"--free-disk", "1B",
		"--alter", fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema),
	}

	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.ErrorIs(t, err, verdict.ErrRefused)
	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.ErrorIs(t, err, verdict.ErrRefused)

	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), dryRun.Cause)
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")
	assert.Equal(t, "integer", qtyType(t, pool, schema))
}

// The route's checks are read only for a statement the route runs. An
// unqualified column rename routes natively, and its dry run still reports
// the rename's rewrite-required plan, with the refusal exit code, rather
// than meet the copy-and-swap admission's re-emitting of the statement in
// its resolved schema, which a column rename does not support.
func TestMigrateDryRunOfANativeStatementReadsNoCopySwapCheck(t *testing.T) {
	url, schema, _ := ordersFixture(t)
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	q := u.Query()
	q.Set("options", "-csearch_path="+schema)
	u.RawQuery = q.Encode()

	cmd := newMigrateCmd(u.String(), "ALTER TABLE orders RENAME COLUMN qty TO quantity")
	cmd.CopyAndSwap = true
	report := dryRunPlanOf(t, cmd)
	assert.Equal(t, router.DispositionRewriteRequired, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteNative, report.Statements[0].Route)
}

// Without --block-writes the run is live: it streams writes through a
// replication slot, which needs logical decoding, so on a server whose
// wal_level is replica the route's preflight refuses it with cause
// copy-and-swap-logical-decoding-unavailable before it creates anything.
// The same command line with --dry-run ends in that same verdict and exit
// code, and creates no slot.
func TestMigrateDryRunRefusesALiveCopySwapWithoutLogicalDecodingLikeTheRun(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=replica")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id  bigint PRIMARY KEY,
			qty integer NOT NULL
		)`, schema))
	require.NoError(t, err)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--free-disk", "1GiB",
		"--keep-old",
		"--alter", fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema),
	}

	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.False(t, readCopySwapFootprint(t, pool, schema).slot, "the dry run created no slot")
	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.ErrorIs(t, err, verdict.ErrRefused)

	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable), dryRun.Cause)
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")
}

// A trigger on orders is a shape the route refuses, and the shape is
// checked before the environment, so on a server whose wal_level is
// replica a live run is refused for the trigger. Beside it the run lists
// the missing logical decoding that a preview of the environment found,
// marked advisory, so the operator learns about the restart-only setting
// in the same refusal. The same command line with --dry-run ends in that
// same verdict, advisory cause included.
func TestMigrateDryRunListsTheEnvironmentBesideAShapeRefusalLikeTheRun(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=replica")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id         bigint PRIMARY KEY,
			qty        integer NOT NULL,
			updated_at timestamptz
		)`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FUNCTION %s.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER orders_set_updated_at
			BEFORE UPDATE ON %[1]s.orders
			FOR EACH ROW EXECUTE FUNCTION %[1]s.set_updated_at()`, schema))
	require.NoError(t, err)
	run := []string{
		"--url", url, "--json",
		"--copy-and-swap",
		"--free-disk", "1GiB",
		"--alter", fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema),
	}

	dryRun, err := runVerdict(t, parseMigrateCommand(t, append(run, "--dry-run")...))
	require.ErrorIs(t, err, verdict.ErrRefused)
	applied, err := runVerdict(t, parseMigrateCommand(t, run...))
	require.ErrorIs(t, err, verdict.ErrRefused)

	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), dryRun.Cause, "the shape cause stays the verdict's own")
	require.Len(t, dryRun.Causes, 2)
	assert.False(t, dryRun.Causes[0].Advisory, "the shape check decided the trigger")
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable), dryRun.Causes[1].Cause)
	assert.True(t, dryRun.Causes[1].Advisory, "a preview found it; the environment check did not run")
	assert.Equal(t, applied, dryRun, "the dry run reports the refusal the run reports")
}

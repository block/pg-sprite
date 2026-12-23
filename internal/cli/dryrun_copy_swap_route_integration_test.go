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
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ordersFixture creates schema.orders with rows in it, whose qty column a
// retype to bigint rewrites, so the planner routes the retype to
// copy-and-swap.
func ordersFixture(t *testing.T) (url, schema string, pool *pgxpool.Pool) {
	t.Helper()
	url = testutil.StartPostgres(t)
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

// qtyType reads the live type of schema.orders.qty.
func qtyType(t *testing.T, pool *pgxpool.Pool, schema string) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'qty'`, schema).Scan(&typ))
	return typ
}

// A retype from integer to bigint rewrites every row, so it routes to
// copy-and-swap, which is in preview and closed unless the run opens it
// with --copy-and-swap. Without the flag the run refuses the retype before
// anything executes, and the dry run must say the same: the run's refusal
// verdict, cause copy-and-swap-not-enabled, and the refusal exit code, so
// a CI gate on the dry run does not pass a change its run refuses.
func TestMigrateDryRunRefusesAClosedCopySwapRetypeLikeApply(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	alter := fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema)

	run := func(cmd *MigrateCmd) verdict.Verdict {
		cmd.JSON = true
		var out strings.Builder
		require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused,
			"the refusal exit code must not depend on --dry-run")
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		return v
	}
	dry := newMigrateCmd(url, alter)
	dry.DryRun = true
	dryRun := run(dry)
	applied := run(newMigrateCmd(url, alter))

	assert.Equal(t, verdict.OutcomeRefused, dryRun.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, dryRun.Class)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, dryRun.Cause)
	assert.Equal(t, schema+".orders", dryRun.Table)
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
	assert.Equal(t, "integer", qtyType(t, pool, schema), "neither the dry run nor the refused run changed the column")
}

// Widening a varchar a partitioned index reads, on a partitioned parent,
// routes to copy-and-swap only because the change would rebuild every
// partition's index. The run takes it as the online partitioned retype
// instead of refusing it, and the dry run, asking the same gate, plans it
// with exit 0 as that execution on the native backend, whose one step is
// the statement, rather than as copy-and-swap.
func TestMigrateDryRunPlansAnOnlinePartitionedRetypeLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id      bigint NOT NULL,
			created date NOT NULL,
			note    varchar(10),
			PRIMARY KEY (id, created)
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE INDEX events_note_idx ON %[1]s.events (note)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf("ALTER TABLE %s.events ALTER COLUMN note TYPE varchar(20)", schema)
	noteType := func() string {
		var typ string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT format_type(atttypid, atttypmod) FROM pg_attribute
			WHERE attrelid = format('%I.events_2026', $1::text)::regclass AND attname = 'note'`, schema).Scan(&typ))
		return typ
	}

	dry := newMigrateCmd(url, alter)
	report := dryRunPlanOf(t, dry)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.Equal(t, planner.ExecutionPartitionedRetype, ps.Execution,
		"the plan names the online retype the run executes, not copy-and-swap")
	assert.Equal(t, planner.RouteNative, ps.Route)
	assert.Equal(t, router.BackendNative, ps.Backend)
	assert.Equal(t, []string{alter}, ps.ExecSQL)
	assert.Equal(t, "character varying(10)", noteType(), "the dry run executes nothing")

	apply := newMigrateCmd(url, alter)
	apply.JSON = true
	var out strings.Builder
	require.NoError(t, apply.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, "character varying(20)", noteType())
}

// The same retype with --copy-and-swap and the flags its run takes: the dry
// run reports the plan the opened route runs, executable on the
// copy-and-swap backend with exit 0, and the run with the flags (offline,
// so the test server needs no logical decoding) executes it through that
// route.
func TestMigrateDryRunPlansAnOpenedCopySwapRetypeLikeApply(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	alter := fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN qty TYPE bigint", schema)

	dry := newMigrateCmd(url, alter)
	dry.CopyAndSwap = true
	dry.FreeDisk = byteSize(testutil.UnlimitedDisk)
	dry.BlockWrites = schema + ".orders"
	report := dryRunPlanOf(t, dry)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteCopyAndSwap, report.Statements[0].Route)
	assert.Equal(t, router.BackendCopyAndSwap, report.Statements[0].Backend)
	assert.Equal(t, router.DispositionExecute, report.Statements[0].Disposition)
	assert.Equal(t, "integer", qtyType(t, pool, schema), "the dry run executes nothing")

	apply := newMigrateCmd(url, alter)
	apply.CopyAndSwap = true
	apply.FreeDisk = byteSize(testutil.UnlimitedDisk)
	apply.BlockWrites = schema + ".orders"
	apply.JSON = true
	var out strings.Builder
	require.NoError(t, apply.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.Equal(t, "bigint", qtyType(t, pool, schema))
}

// refusedDesiredResult runs the desired-state command, which must end in
// the refusal exit code whether or not it is a dry run, and returns the
// result it printed.
func refusedDesiredResult(t *testing.T, cmd *MigrateCmd) migrate.DesiredResult {
	t.Helper()
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused,
		"the refusal exit code must not depend on --dry-run")
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	return result
}

// A desired file that adds a column and widens the varchar a partitioned
// index reads plans the ADD COLUMN and then the online partitioned retype.
// One partition's index has its own storage parameter, which the copy that
// would replace it would not carry, so the run refuses the whole plan
// before the ADD COLUMN commits, and the desired-state dry run, reading the
// same index trees, ends in that same result.
func TestMigrateDesiredDryRunRefusesAnOnlineRetypeIndexShapeLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id      bigint NOT NULL,
			created date NOT NULL,
			note    varchar(10),
			PRIMARY KEY (id, created)
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE INDEX events_note_idx ON %[1]s.events (note);
		ALTER INDEX %[1]s.events_2026_note_idx SET (fillfactor = 70)`, schema))
	require.NoError(t, err)
	desired := `CREATE TABLE events (
 id bigint NOT NULL,
 created date NOT NULL,
 note varchar(20),
 extra integer,
 PRIMARY KEY (id, created)
) PARTITION BY RANGE (created);

CREATE INDEX events_note_idx ON events (note);`

	dryRun := refusedDesiredResult(t, desiredCommand(t, url, schema, desired, "--dry-run"))
	applied := refusedDesiredResult(t, desiredCommand(t, url, schema, desired))

	assert.Equal(t, verdict.OutcomeRefused, dryRun.Outcome)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, dryRun.Cause)
	assert.Empty(t, dryRun.Verdicts, "whole-plan admission runs no statement")
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
	var extra int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_attribute
		WHERE attrelid = format('%I.events', $1::text)::regclass AND attname = 'extra'`, schema).Scan(&extra))
	assert.Zero(t, extra, "the ADD COLUMN planned ahead of the retype did not commit")
}

// A desired file that retypes qty plans the retype through copy-and-swap,
// and the run refuses the whole plan while the route is closed; the
// desired-state dry run ends in that same result.
func TestMigrateDesiredDryRunRefusesAClosedCopySwapPlanLikeApply(t *testing.T) {
	url, schema, pool := ordersFixture(t)
	desired := `CREATE TABLE orders (
 id bigint PRIMARY KEY,
 qty bigint NOT NULL
 );`

	dryRun := refusedDesiredResult(t, desiredCommand(t, url, schema, desired, "--dry-run"))
	applied := refusedDesiredResult(t, desiredCommand(t, url, schema, desired))

	assert.Equal(t, verdict.OutcomeRefused, dryRun.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, dryRun.Cause)
	assert.Empty(t, dryRun.Verdicts, "whole-plan admission runs no statement")
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
	assert.Equal(t, "integer", qtyType(t, pool, schema), "nothing ran")
}

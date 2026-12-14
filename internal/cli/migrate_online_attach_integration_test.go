package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An ATTACH PARTITION with a FOR VALUES bound plans as the online attach:
// the dry run reports it executable with the online-attach execution and
// attaches nothing, and the apply attaches the table, which then carries the
// bound the statement gave it. With no DEFAULT partition the attach opens no
// write window, so a dry run under --accept-default-write-window neither
// records nor warns of one. A DEFAULT bound takes the online attach too: the
// table, holding no row of 2026's or 2027's bound, is attached as the
// DEFAULT partition.
func TestMigrateAlterAttachesAPartitionOnline(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    CONSTRAINT orders_pkey PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.orders_2027 (id bigint, day date);
		INSERT INTO %[1]s.orders_2027 SELECT g, DATE '2027-01-01' + (g %% 365) FROM generate_series(1, 200) g;
		CREATE TABLE %[1]s.orders_other (id bigint NOT NULL, day date NOT NULL)`, schema))
	require.NoError(t, err)
	boundOf := func(table string) string {
		var bound string
		require.NoError(t, pool.QueryRow(t.Context(),
			fmt.Sprintf(`SELECT COALESCE(pg_get_expr(relpartbound, oid), '') FROM pg_class WHERE oid = '%s.%s'::regclass`, schema, table)).Scan(&bound))
		return bound
	}
	alter := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	report := dryRunPlan(t, url, alter)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineAttach, report.Statements[0].Execution)
	assert.Empty(t, report.Statements[0].Guidance)
	assert.Empty(t, boundOf("orders_2027"), "the dry run attaches nothing")

	// With no DEFAULT partition the attach opens no write window, so an
	// acknowledgement naming the table accepts nothing the plan records.
	accepting := newMigrateCmd(url, alter)
	accepting.AcceptDefaultWriteWindow = schema + ".orders"
	accepted := dryRunPlanOf(t, accepting)
	assert.Equal(t, router.DispositionExecute, accepted.Disposition)
	require.Len(t, accepted.Statements, 1)
	assert.False(t, accepted.Statements[0].AcceptsDefaultWriteWindow, "a parent with no DEFAULT partition has no window to accept")
	accepting = newMigrateCmd(url, alter)
	accepting.AcceptDefaultWriteWindow = schema + ".orders"
	text, err := dryRunOutput(t, accepting, false)
	require.NoError(t, err)
	assert.NotContains(t, text, defaultWriteWindowWarning)

	v, err := runMigrate(t, newMigrateCmd(url, alter))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".orders", v.Table)
	assert.Contains(t, v.Detail, "then attached it FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')")
	assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", boundOf("orders_2027"))

	deflt := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_other DEFAULT`, schema)
	defaultReport := dryRunPlan(t, url, deflt)
	assert.Equal(t, router.DispositionExecute, defaultReport.Disposition)
	require.Len(t, defaultReport.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineAttach, defaultReport.Statements[0].Execution)
	assert.Empty(t, boundOf("orders_other"), "the dry run attaches nothing")

	v, err = runMigrate(t, newMigrateCmd(url, deflt))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, "DEFAULT", boundOf("orders_other"))
}

// Beside a DEFAULT partition the online attach opens a write window on it,
// which only --accept-default-write-window accepts, and the dry run reads the
// same catalog the run does. Without the flag the dry run ends in the run's
// own by-design refusal, with the refusal exit code, so a CI gate on it does
// not pass an attach its run refuses; with the flag it plans the attach the
// accepted run executes, records the accepted window in the JSON plan and
// warns of it in the text plan, and neither dry run gives either table
// anything. A flag naming another table is rejected as the run rejects it.
// Once the table is attached, rerunning the statement only drops leftover
// proofs and opens no window, so both admit it without the flag, and with
// the flag the plan records no window. A statement naming the attached table
// under another bound is stopped by both with
// attach-partition-under-another-bound, which leaves the table as it is.
func TestMigrateDryRunDecidesTheDefaultWriteWindowLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT;
		INSERT INTO %[1]s.orders VALUES (1, DATE '2030-06-01');
		CREATE TABLE %[1]s.orders_2027 (
		    id  bigint NOT NULL,
		    day date NOT NULL
		);
		INSERT INTO %[1]s.orders_2027 SELECT g, DATE '2027-01-01' + (g %% 365) FROM generate_series(1, 200) g`, schema))
	require.NoError(t, err)
	parent := schema + ".orders"
	alter := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)
	checksOn := func(table string) int {
		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_constraint WHERE conrelid = $1::regclass AND contype = 'c'`, schema+"."+table).Scan(&n))
		return n
	}
	refusal := func(cmd *MigrateCmd) verdict.Verdict {
		v, err := runMigrate(t, cmd)
		require.ErrorIs(t, err, verdict.ErrRefused, "the refusal exit code must not depend on --dry-run")
		return v
	}
	withWindow := func(cmd *MigrateCmd, ack string) *MigrateCmd {
		cmd.AcceptDefaultWriteWindow = ack
		return cmd
	}
	dry := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.DryRun = true
		return cmd
	}

	dryRefusal := refusal(dry(newMigrateCmd(url, alter)))
	assert.Equal(t, verdict.OutcomeRefused, dryRefusal.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, dryRefusal.Reason)
	assert.Equal(t, verdict.ClassByDesign, dryRefusal.Class)
	assert.Equal(t, verdict.CauseDefaultWriteWindow, dryRefusal.Cause)
	assert.Equal(t, parent, dryRefusal.Table)
	assert.Equal(t, refusal(newMigrateCmd(url, alter)), dryRefusal, "the dry run must report the refusal the run reports")
	// The refused dry run prints the refusal, not a plan, and records no
	// accepted window in either form.
	refusedJSON, err := dryRunOutput(t, newMigrateCmd(url, alter), true)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.NotContains(t, refusedJSON, "accepts_default_write_window")
	refusedText, err := dryRunOutput(t, newMigrateCmd(url, alter), false)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.NotContains(t, refusedText, defaultWriteWindowWarning)

	accepted := dryRunPlanOf(t, withWindow(newMigrateCmd(url, alter), parent))
	assert.Equal(t, router.DispositionExecute, accepted.Disposition)
	require.Len(t, accepted.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineAttach, accepted.Statements[0].Execution)
	assert.True(t, accepted.Statements[0].AcceptsDefaultWriteWindow, "the plan records that the run accepts the DEFAULT partition's write window")
	assert.Equal(t, accepted.ComputeFingerprint(), accepted.Fingerprint)
	acceptedText, err := dryRunOutput(t, withWindow(newMigrateCmd(url, alter), parent), false)
	require.NoError(t, err)
	assert.Contains(t, acceptedText, defaultWriteWindowWarning, "the text plan names the accepted window")
	assert.Contains(t, acceptedText, "SQLSTATE 23514")
	assert.Zero(t, checksOn("orders_2027"), "neither dry run gives the table a proof")
	assert.Zero(t, checksOn("orders_default"), "neither dry run gives the DEFAULT partition a proof")

	var out strings.Builder
	err = dry(withWindow(newMigrateCmd(url, alter), schema+".orders_2027")).run(t.Context(), &out)
	require.ErrorIs(t, err, migrate.ErrAcceptDefaultWriteWindowMismatch)
	assert.Empty(t, out.String(), "a rejected acknowledgement plans nothing")

	v, err := runMigrate(t, withWindow(newMigrateCmd(url, alter), parent))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)

	rerun := dryRunPlan(t, url, alter)
	assert.Equal(t, router.DispositionExecute, rerun.Disposition)
	acceptedRerun := dryRunPlanOf(t, withWindow(newMigrateCmd(url, alter), parent))
	require.Len(t, acceptedRerun.Statements, 1)
	assert.False(t, acceptedRerun.Statements[0].AcceptsDefaultWriteWindow, "an attached table's rerun opens no window to accept")
	v, err = runMigrate(t, newMigrateCmd(url, alter))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)

	// orders_2027 is attached FOR VALUES FROM ('2027-01-01') TO
	// ('2028-01-01'); this statement asks for half of that year.
	otherBound := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2027-07-01')`, schema)
	out.Reset()
	err = dry(newMigrateCmd(url, otherBound)).run(t.Context(), &out)
	require.Error(t, err, "the dry run stops where the run stops")
	assert.Equal(t, executor.CodeAttachPartitionUnderAnotherBound, executor.OutcomeCode(err))
	v, err = runMigrate(t, newMigrateCmd(url, otherBound))
	require.Error(t, err)
	assert.Equal(t, string(executor.CodeAttachPartitionUnderAnotherBound), v.Code)
	var bound string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE oid = $1::regclass`, schema+".orders_2027").Scan(&bound))
	assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", bound, "the table keeps its bound")
}

// defaultWriteWindowWarning is the label of the text plan's warning that the
// run accepts the DEFAULT partition's write window.
const defaultWriteWindowWarning = "warning[default-write-window]:"

// dryRunOutput runs cmd as a dry run and returns what it printed: the JSON
// report or verdict when asJSON is set, the text report otherwise.
func dryRunOutput(t *testing.T, cmd *MigrateCmd, asJSON bool) (string, error) {
	t.Helper()
	cmd.DryRun = true
	cmd.JSON = asJSON
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	return out.String(), err
}

// The online attach refuses a table that does not exist before it gives the
// parent anything, and the dry run reads the same catalog, so it ends in the
// same refusal verdict and exit code rather than a plan.
func TestMigrateDryRunRefusesAnAttachOfAMissingTableLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL
		) PARTITION BY RANGE (day)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	applied, err := runMigrate(t, newMigrateCmd(url, alter))
	require.ErrorIs(t, err, verdict.ErrRefused)

	dry := newMigrateCmd(url, alter)
	dry.DryRun = true
	planned, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused, "the refusal exit code must not depend on --dry-run")
	assert.Equal(t, verdict.ReasonUnsupportedStatement, planned.Reason)
	assert.Equal(t, applied, planned, "the dry run must report the refusal the run reports")
}

// The run checks the destructive acknowledgement and then the
// accept-default-write-window one before it reads the table, so a dry run of
// a DROP COLUMN fails where the run fails: with only the window flag naming
// another table it is that mismatch, not the destructive refusal verdict the
// later gate would give, and with both flags naming another table it is the
// destructive mismatch.
func TestMigrateDryRunChecksTheAcknowledgementsInTheRunsOrder(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id   bigint NOT NULL,
		    note text
		)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf(`ALTER TABLE %[1]s.orders DROP COLUMN note`, schema)

	windowOnly := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.AcceptDefaultWriteWindow = schema + ".another"
		return cmd
	}
	both := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.AllowDestructive = schema + ".other"
		cmd.AcceptDefaultWriteWindow = schema + ".another"
		return cmd
	}
	for _, c := range []struct {
		name  string
		flags func(*MigrateCmd) *MigrateCmd
		want  error
	}{
		{"the window flag alone", windowOnly, migrate.ErrAcceptDefaultWriteWindowMismatch},
		{"both flags", both, migrate.ErrAllowDestructiveMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			var runOut strings.Builder
			require.ErrorIs(t, c.flags(newMigrateCmd(url, alter)).run(t.Context(), &runOut), c.want)
			assert.Empty(t, runOut.String(), "a rejected acknowledgement reports no verdict")

			dry := c.flags(newMigrateCmd(url, alter))
			dry.DryRun = true
			var dryOut strings.Builder
			require.ErrorIs(t, dry.run(t.Context(), &dryOut), c.want, "the dry run must fail where the run fails")
			assert.Empty(t, dryOut.String(), "a rejected acknowledgement plans nothing")
		})
	}
	var note int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM pg_catalog.pg_attribute
		WHERE attrelid = $1::regclass
		  AND attname = 'note'
		  AND NOT attisdropped`, schema+".orders").Scan(&note))
	assert.Equal(t, 1, note, "no run dropped the column")
}

// An index rename runs through its own executor, which reads no
// acknowledgement, so the run ignores --accept-default-write-window naming
// another table, and the dry run plans the rename rather than rejecting the
// flag.
func TestMigrateDryRunIgnoresTheDefaultWindowFlagForAnIndexRenameLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id bigint NOT NULL
		);
		CREATE INDEX orders_id_idx ON %[1]s.orders (id)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf(`ALTER INDEX %[1]s.orders_id_idx RENAME TO orders_id_key`, schema)

	dry := newMigrateCmd(url, alter)
	dry.AcceptDefaultWriteWindow = schema + ".other"
	planned := dryRunPlanOf(t, dry)
	assert.Equal(t, router.DispositionExecute, planned.Disposition)

	run := newMigrateCmd(url, alter)
	run.AcceptDefaultWriteWindow = schema + ".other"
	v, err := runMigrate(t, run)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
}

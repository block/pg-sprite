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
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// eventsTreeFixture creates schema.events, partitioned by RANGE (id) on its
// bigint primary key, with a leaf and a sub-partitioned partition whose two
// leaves sit a level down, 3000 rows across the three leaves. A retype of
// qty from integer to bigint rewrites every row, so the planner routes it
// to copy-and-swap.
func eventsTreeFixture(t *testing.T, url string) (schema string, pool *pgxpool.Pool) {
	t.Helper()
	p, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(p.Close)
	schema = testutil.NewSchema(t, p)
	_, err = p.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id  bigint PRIMARY KEY,
			qty integer NOT NULL
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events
			FOR VALUES FROM (0) TO (1000);
		CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_high_a PARTITION OF %[1]s.events_high
			FOR VALUES FROM (1000) TO (2000);
		CREATE TABLE %[1]s.events_high_b PARTITION OF %[1]s.events_high
			FOR VALUES FROM (2000) TO (3000);
		INSERT INTO %[1]s.events
			SELECT g, g %% 10 FROM generate_series(0, 2999) g`, schema))
	require.NoError(t, err)
	return schema, p
}

// retypeEventsQty is the statement every run here carries.
const retypeEventsQty = "ALTER TABLE %s.events ALTER COLUMN qty TYPE bigint"

// assertTreeRetyped checks that every relation of the events tree has a
// bigint qty and that the tree still holds its 3000 rows.
func assertTreeRetyped(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	for _, name := range []string{"events", "events_low", "events_high", "events_high_a", "events_high_b"} {
		assert.Equal(t, "bigint", qtyTypeIn(t, pool, schema, name), "%s has the statement's shape", name)
	}
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.events`, schema)).Scan(&rows))
	assert.Equal(t, 3000, rows)
}

// qtyTypeIn reads the declared type of qty in schema.table.
func qtyTypeIn(t *testing.T, pool *pgxpool.Pool, schema, table string) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT data_type FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND column_name = 'qty'`, schema, table).Scan(&typ))
	return typ
}

// treeVerdict runs cmd as JSON and returns its verdict, requiring the exit
// the outcome implies: none for an executed run, the refusal exit for a
// refused one.
func treeVerdict(t *testing.T, cmd *MigrateCmd, refused bool) verdict.Verdict {
	t.Helper()
	cmd.JSON = true
	v, err := runVerdict(t, cmd)
	if refused {
		require.ErrorIs(t, err, verdict.ErrRefused)
	} else {
		require.NoError(t, err)
	}
	return v
}

// A retype that rewrites every row of a partitioned table runs from the
// migrate front door through copy-and-swap, offline under --block-writes:
// the dry run plans it on the copy-and-swap backend and changes nothing,
// and the run builds a shadow tree, copies it leaf by leaf, swaps it in
// under the source's names, and leaves every partition at every depth with
// the new type and all of its rows.
func TestMigrateRunsAPartitionedTableRetypeViaCopyAndSwapWithWritesBlocked(t *testing.T) {
	url := testutil.StartPostgres(t)
	schema, pool := eventsTreeFixture(t, url)
	alter := fmt.Sprintf(retypeEventsQty, schema)
	cmd := func() *MigrateCmd {
		c := newMigrateCmd(url, alter)
		c.CopyAndSwap = true
		c.FreeDisk = byteSize(testutil.UnlimitedDisk)
		c.BlockWrites = schema + ".events"
		return c
	}

	dry := cmd()
	report := dryRunPlanOf(t, dry)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.RouteCopyAndSwap, report.Statements[0].Route)
	assert.Equal(t, router.BackendCopyAndSwap, report.Statements[0].Backend)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, "integer", qtyTypeIn(t, pool, schema, "events_low"), "the dry run executes nothing")

	v := treeVerdict(t, cmd(), false)

	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.True(t, v.WritesBlocked)
	assertTreeRetyped(t, pool, schema)
}

// The same retype on a server that decodes WAL runs live: the run follows
// the root's publication while it copies the leaves, so the table takes
// writes throughout, and ends with every partition retyped.
func TestMigrateRunsAPartitionedTableRetypeViaCopyAndSwapLive(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s")
	schema, pool := eventsTreeFixture(t, url)
	apply := newMigrateCmd(url, fmt.Sprintf(retypeEventsQty, schema))
	apply.CopyAndSwap = true
	apply.FreeDisk = byteSize(testutil.UnlimitedDisk)

	v := treeVerdict(t, apply, false)

	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.False(t, v.WritesBlocked, "a live run blocks no writes")
	assertTreeRetyped(t, pool, schema)
}

// A desired file that retypes qty on the partitioned table plans the
// change on the copy-and-swap backend, and migrate --desired, which always
// runs live, executes it through the tree copy-and-swap: the partitions,
// which the file does not declare, are rebuilt with the root's new shape.
func TestMigrateDesiredRunsAPartitionedTableRetypeViaCopyAndSwap(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s")
	schema, pool := eventsTreeFixture(t, url)
	desired := `CREATE TABLE events (
 id bigint PRIMARY KEY,
 qty bigint NOT NULL
 ) PARTITION BY RANGE (id);`

	var out strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, desired, "--copy-and-swap", "--free-disk", "1TiB").run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result), out.String())

	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome)
	require.Len(t, result.Verdicts, 1)
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, result.Verdicts[0].Outcome)
	assertTreeRetyped(t, pool, schema)
}

// --max-partitions caps the leaves a run copies, since the swap renames
// every partition under one lock on the whole tree. The events tree has
// three leaves, so a ceiling of two refuses it as
// copy-and-swap-partition-count before anything is built, and the dry run
// ends in the run's whole refusal verdict, exit code included.
func TestMigrateRefusesAPartitionedTableOverTheLeafCeilingAndTheDryRunAgrees(t *testing.T) {
	url := testutil.StartPostgres(t)
	schema, pool := eventsTreeFixture(t, url)
	cmd := func(dryRun bool) *MigrateCmd {
		c := newMigrateCmd(url, fmt.Sprintf(retypeEventsQty, schema))
		c.CopyAndSwap = true
		c.FreeDisk = byteSize(testutil.UnlimitedDisk)
		c.BlockWrites = schema + ".events"
		c.MaxPartitions = 2
		c.DryRun = dryRun
		return c
	}

	dryRun := treeVerdict(t, cmd(true), true)
	applied := treeVerdict(t, cmd(false), true)

	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, applied.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCausePartitionCount), applied.Cause)
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
	assert.Equal(t, "integer", qtyTypeIn(t, pool, schema, "events_low"), "nothing was built or swapped")
}

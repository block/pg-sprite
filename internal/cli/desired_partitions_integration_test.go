package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// partitionsFixture starts a server and creates, in a schema of its own, the
// partitioned events table with January's partition, and returns the URL,
// a pool, and the schema.
func partitionsFixture(t *testing.T) (string, *pgxpool.Pool, string) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id      bigint NOT NULL,
			created date   NOT NULL
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026_01 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')`, schema))
	require.NoError(t, err)
	return url, pool, schema
}

// livePartitions returns the names of the partitions of schema.events, in
// name order.
func livePartitions(t *testing.T, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT c.relname
		FROM pg_catalog.pg_inherits i
		JOIN pg_catalog.pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = $1::regclass
		ORDER BY c.relname`, schema+".events")
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

// januaryAndFebruary declares the live January partition and a February
// partition the parent lacks.
const januaryAndFebruary = `CREATE TABLE events_2026_01 PARTITION OF events
	FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
CREATE TABLE events_2026_02 PARTITION OF events
	FOR VALUES FROM ('2026-02-01') TO ('2026-03-01');
`

// A partitions file that declares a partition the parent lacks: diff plans
// one create-partition, routed to the online create of a partition, and
// creates nothing; migrate --desired --dry-run prints the same plan and
// creates nothing; migrate --desired creates the partition; and diff then
// plans nothing, exit 0.
func TestDesiredPartitionsFileDiffsAndConverges(t *testing.T) {
	url, pool, schema := partitionsFixture(t)

	diff := newDiffCmd(t, url, schema, januaryAndFebruary)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out))
	var reviewed plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &reviewed), out.String())
	assert.Equal(t, "events", reviewed.Table)
	assert.Equal(t, router.DispositionExecute, reviewed.Disposition)
	require.Len(t, reviewed.Statements, 1)
	assert.Equal(t, schemadiff.ChangeCreatePartition, reviewed.Statements[0].Kind)
	assert.Equal(t, planner.ExecutionOnlineCreatePartition, reviewed.Statements[0].Execution)
	assert.Equal(t, fmt.Sprintf("CREATE TABLE %[1]s.events_2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')", schema),
		reviewed.Statements[0].SQL)
	assert.Empty(t, reviewed.Advisories, "the file matches the live January partition")
	assert.Equal(t, []string{"events_2026_01"}, livePartitions(t, pool, schema), "diff creates nothing")

	dryRun := desiredCommand(t, url, schema, januaryAndFebruary, "--dry-run")
	out.Reset()
	require.NoError(t, dryRun.run(t.Context(), &out))
	var previewed plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &previewed), out.String())
	assert.Equal(t, reviewed, previewed, "the dry run prints the plan diff prints")
	assert.Equal(t, []string{"events_2026_01"}, livePartitions(t, pool, schema), "the dry run creates nothing")

	run := desiredCommand(t, url, schema, januaryAndFebruary, "--expect-fingerprint", reviewed.Fingerprint)
	out.Reset()
	require.NoError(t, run.run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result), out.String())
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	assert.Len(t, result.Verdicts, 1)
	assert.Equal(t, []string{"events_2026_01", "events_2026_02"}, livePartitions(t, pool, schema))

	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	var converged plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &converged), out.String())
	assert.Empty(t, converged.Statements, "the parent has every partition the file declares")
	assert.Empty(t, converged.Advisories)
}

// migrate --desired --dry-run compares --expect-fingerprint as the run does:
// a pin for another plan ends in the run's fingerprint-mismatch refusal,
// exit 2, naming the plan's own fingerprint, and the plan's fingerprint
// passes. Neither creates a partition.
func TestDesiredPartitionsFileDryRunComparesThePin(t *testing.T) {
	url, pool, schema := partitionsFixture(t)

	diff := newDiffCmd(t, url, schema, januaryAndFebruary)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out))
	var reviewed plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &reviewed), out.String())

	stale := desiredCommand(t, url, schema, januaryAndFebruary, "--dry-run", "--expect-fingerprint", "sha256:stale")
	out.Reset()
	require.ErrorIs(t, stale.run(t.Context(), &out), verdict.ErrRefused)
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result), out.String())
	assert.Equal(t, verdict.OutcomeRefused, result.Outcome)
	assert.Equal(t, verdict.ReasonPlanFingerprintMismatch, result.Reason)
	assert.Contains(t, result.Detail, reviewed.Fingerprint)

	current := desiredCommand(t, url, schema, januaryAndFebruary, "--dry-run", "--expect-fingerprint", reviewed.Fingerprint)
	out.Reset()
	require.NoError(t, current.run(t.Context(), &out))
	var previewed plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &previewed), out.String())
	assert.Equal(t, reviewed.Fingerprint, previewed.Fingerprint)

	assert.Equal(t, []string{"events_2026_01"}, livePartitions(t, pool, schema), "a dry run creates nothing")
}

// A partitions file the live parent has outgrown: the file declares January
// as live and February under another bound than the live one, and the
// parent also holds March, which the file does not declare, as a partition
// manager would leave it. diff plans nothing and exits 0, and reports
// February as partition-bound-differs and March as partition-undeclared,
// each with the bounds as the server prints them.
func TestDesiredPartitionsFileReportsPartitionsItDoesNotMatch(t *testing.T) {
	url, pool, schema := partitionsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_2026_02 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-02-01') TO ('2026-02-15');
		CREATE TABLE %[1]s.events_2026_03 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')`, schema))
	require.NoError(t, err)

	diff := newDiffCmd(t, url, schema, januaryAndFebruary)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Empty(t, report.Statements, "the plan never re-bounds or detaches a partition")
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, []schemadiff.Advisory{
		{
			Kind:         schemadiff.AdvisoryPartitionBoundDiffers,
			Partition:    "events_2026_02",
			Bound:        "FOR VALUES FROM ('2026-02-01') TO ('2026-02-15')",
			DesiredBound: "FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')",
		},
		{
			Kind:      schemadiff.AdvisoryPartitionUndeclared,
			Partition: "events_2026_03",
			Bound:     "FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')",
		},
	}, report.Advisories)
}

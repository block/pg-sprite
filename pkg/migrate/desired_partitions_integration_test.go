package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests converge a partitioned table onto a desired partitions file:
// a file of CREATE TABLE ... PARTITION OF statements for one parent, shaped
// like a relay's events table, whose partition manager adds a monthly
// partition each month and moves its empty catch-all partition later.

// eventsParent is the partitioned parent the partitions files below declare
// partitions of. Its own desired file declares it; a partitions file only
// adds partitions to it.
const eventsParent = `
	CREATE TABLE %[1]s.events (
	    community_id uuid NOT NULL,
	    id bytea NOT NULL,
	    created_at timestamptz NOT NULL,
	    kind int NOT NULL,
	    content text NOT NULL,
	    PRIMARY KEY (community_id, created_at, id)
	) PARTITION BY RANGE (created_at);
	CREATE INDEX events_community_kind ON %[1]s.events (community_id, kind, created_at DESC)`

// eventsPartitionsFile is the desired partitions file: the static layout,
// with a past partition below the first month and a catch-all above the
// last. Its names are unqualified and resolve in the target schema.
const eventsPartitionsFile = `
-- The static layout. The relay's partition manager adds later monthlies
-- at runtime and moves the catch-all past them.
CREATE TABLE events_p_past PARTITION OF events
    FOR VALUES FROM (MINVALUE) TO ('2026-01-01');
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
CREATE TABLE events_p2026_02 PARTITION OF events
    FOR VALUES FROM ('2026-02-01') TO ('2026-03-01');
CREATE TABLE events_p2026_03 PARTITION OF events
    FOR VALUES FROM ('2026-03-01') TO ('2026-04-01');
CREATE TABLE events_p_future PARTITION OF events
    FOR VALUES FROM ('2026-04-01') TO (MAXVALUE);
`

// partitionsServer starts a server and returns a function that makes a
// schema holding the events parent with the given partitions, and the run
// options, whose connection the online create dials.
func partitionsServer(t *testing.T) func(t *testing.T, partitions string) (*pgxpool.Pool, migrate.Options, string) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return func(t *testing.T, partitions string) (*pgxpool.Pool, migrate.Options, string) {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(eventsParent, schema))
		require.NoError(t, err)
		if partitions != "" {
			_, err = pool.Exec(t.Context(), fmt.Sprintf(partitions, schema))
			require.NoError(t, err)
		}
		opts := runOptions()
		opts.Connection = dbconn.Config{URL: url}
		return pool, opts, schema
	}
}

// parsePartitions parses a desired partitions file.
func parsePartitions(t *testing.T, sql string) statement.DesiredPartitions {
	t.Helper()
	file, err := statement.ParseDesiredFile(sql)
	require.NoError(t, err)
	desired, ok := file.Partitions()
	require.True(t, ok, "the file declares partitions")
	return desired
}

// livePartitions lists the partitions of schema.events by name, each with
// its bound as the server prints it.
func livePartitions(t *testing.T, pool *pgxpool.Pool, schema string) map[string]string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT c.relname, pg_get_expr(c.relpartbound, c.oid)
		FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = $1::regclass`, schema+".events")
	require.NoError(t, err)
	defer rows.Close()
	live := map[string]string{}
	for rows.Next() {
		var name, bound string
		require.NoError(t, rows.Scan(&name, &bound))
		live[name] = bound
	}
	require.NoError(t, rows.Err())
	return live
}

// An events parent with no partitions gets every partition the file
// declares: the plan creates each, in file order, as the online create of a
// partition, the run creates them with the parent's key and index, and a
// fresh plan of the same file then plans nothing and notes nothing.
func TestRunDesiredPartitionsCreatesEveryDeclaredPartition(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, opts, schema := newSchema(t, "")
	desired := parsePartitions(t, eventsPartitionsFile)

	report, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Equal(t, "events", report.Table)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Empty(t, report.Advisories)
	require.Len(t, report.Statements, 5)
	assert.Equal(t, fmt.Sprintf("CREATE TABLE %[1]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM (minvalue) TO ('2026-01-01')", schema),
		report.Statements[0].SQL)
	for _, st := range report.Statements {
		assert.Equal(t, schemadiff.ChangeCreatePartition, st.Kind)
		assert.Equal(t, planner.ExecutionOnlineCreatePartition, st.Execution, "never the plain statement, which locks the parent")
		assert.False(t, st.Destructive)
	}

	res, err := migrate.RunDesiredPartitions(t.Context(), pool,
		migrate.PartitionsRequest{Schema: schema, Desired: desired, ExpectedFingerprint: report.Fingerprint}, opts)
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Verdicts, 5)
	for _, v := range res.Verdicts {
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	}
	live := livePartitions(t, pool, schema)
	assert.Len(t, live, 5)
	assert.Equal(t, "FOR VALUES FROM (MINVALUE) TO ('2026-01-01 00:00:00+00')", live["events_p_past"])
	assert.Equal(t, "FOR VALUES FROM ('2026-04-01 00:00:00+00') TO (MAXVALUE)", live["events_p_future"])
	assert.Equal(t, 1, constraintsOn(t, pool, schema, "events_p2026_01"), "the partition carries the parent's primary key, and no proof CHECK is left behind")

	again, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Empty(t, again.Statements, "a rerun plans nothing")
	assert.Empty(t, again.Advisories)
}

// A live parent whose partition manager added a monthly the file does not
// declare and moved the catch-all past it plans nothing: the plan never
// drops, detaches, or re-bounds a partition, and notes the monthly and the
// catch-all's moved bound instead of refusing, so a run over such a live
// table converges with nothing to run.
func TestRunDesiredPartitionsLeavesRuntimePartitionsAlone(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, opts, schema := newSchema(t, `
		CREATE TABLE %[1]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM (MINVALUE) TO ('2026-01-01');
		CREATE TABLE %[1]s.events_p2026_01 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
		CREATE TABLE %[1]s.events_p2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01');
		CREATE TABLE %[1]s.events_p2026_03 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-03-01') TO ('2026-04-01');
		CREATE TABLE %[1]s.events_p2026_04 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-04-01') TO ('2026-05-01');
		CREATE TABLE %[1]s.events_p_future PARTITION OF %[1]s.events FOR VALUES FROM ('2026-05-01') TO (MAXVALUE)`)
	desired := parsePartitions(t, eventsPartitionsFile)

	report, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Empty(t, report.Statements)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, []schemadiff.Advisory{
		{
			Kind:         schemadiff.AdvisoryPartitionBoundDiffers,
			Partition:    "events_p_future",
			Bound:        "FOR VALUES FROM ('2026-05-01 00:00:00+00') TO (MAXVALUE)",
			DesiredBound: "FOR VALUES FROM ('2026-04-01 00:00:00+00') TO (MAXVALUE)",
		},
		{
			Kind:      schemadiff.AdvisoryPartitionUndeclared,
			Partition: "events_p2026_04",
			Bound:     "FOR VALUES FROM ('2026-04-01 00:00:00+00') TO ('2026-05-01 00:00:00+00')",
		},
	}, report.Advisories)

	res, err := migrate.RunDesiredPartitions(t.Context(), pool, migrate.PartitionsRequest{Schema: schema, Desired: desired}, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Empty(t, res.Verdicts, "nothing ran")
	assert.Len(t, livePartitions(t, pool, schema), 6, "no partition was dropped or added")
}

// A declared monthly missing between partitions the parent has is created
// as the online create of a partition, while a reader holds the parent:
// the table is created standalone and attached without the ACCESS
// EXCLUSIVE the plain statement would queue for behind the reader.
func TestRunDesiredPartitionsCreatesAMissingPartitionOnline(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, opts, schema := newSchema(t, `
		CREATE TABLE %[1]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM (MINVALUE) TO ('2026-01-01');
		CREATE TABLE %[1]s.events_p2026_01 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
		CREATE TABLE %[1]s.events_p2026_03 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-03-01') TO ('2026-04-01');
		CREATE TABLE %[1]s.events_p_future PARTITION OF %[1]s.events FOR VALUES FROM ('2026-04-01') TO (MAXVALUE)`)
	desired := parsePartitions(t, eventsPartitionsFile)

	report, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Empty(t, report.Advisories)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, fmt.Sprintf("CREATE TABLE %[1]s.events_p2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')", schema),
		report.Statements[0].SQL)
	assert.Equal(t, planner.ExecutionOnlineCreatePartition, report.Statements[0].Execution)

	reader, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Rollback(context.WithoutCancel(t.Context()))) })
	_, err = reader.Exec(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.events`, schema))
	require.NoError(t, err)

	res, err := migrate.RunDesiredPartitions(t.Context(), pool,
		migrate.PartitionsRequest{Schema: schema, Desired: desired, ExpectedFingerprint: report.Fingerprint}, opts)
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Verdicts, 1)
	assert.Contains(t, res.Verdicts[0].Detail, "without locking the parent against reads or writes")
	assert.Equal(t, "FOR VALUES FROM ('2026-02-01 00:00:00+00') TO ('2026-03-01 00:00:00+00')", livePartitions(t, pool, schema)["events_p2026_02"])
}

// A declared partition whose bound overlaps a live partition is refused at
// planning, before anything runs: here the live catch-all already starts
// inside the missing monthly, which PostgreSQL would reject at the attach.
// Nothing is created, not even the other missing partition, whose bound
// overlaps nothing.
func TestRunDesiredPartitionsRefusesAnOverlappingBound(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, opts, schema := newSchema(t, `
		CREATE TABLE %[1]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM (MINVALUE) TO ('2026-01-01');
		CREATE TABLE %[1]s.events_p2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01');
		CREATE TABLE %[1]s.events_p_future PARTITION OF %[1]s.events FOR VALUES FROM ('2026-03-15') TO (MAXVALUE)`)
	desired := parsePartitions(t, eventsPartitionsFile)

	_, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CausePartitionBoundOverlap, refused.Cause)

	res, err := migrate.RunDesiredPartitions(t.Context(), pool, migrate.PartitionsRequest{Schema: schema, Desired: desired}, opts)
	require.NoError(t, err, "an overlap is a refusal, not an error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
	assert.Equal(t, verdict.ClassByDesign, res.Class)
	assert.Contains(t, res.Detail, "events_p2026_03")
	assert.Empty(t, res.Verdicts, "nothing was attempted")
	live := livePartitions(t, pool, schema)
	assert.Len(t, live, 3, "neither missing partition was created")
	assert.NotContains(t, live, "events_p2026_01")
}

// A partitions file whose parent does not exist is refused before anything
// runs, as environmental: the parent's own desired file runs first.
func TestRunDesiredPartitionsRefusesAMissingParent(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, opts, schema := newSchema(t, "")
	desired := parsePartitions(t, `CREATE TABLE audit_p1 PARTITION OF audit FOR VALUES FROM (1) TO (2);`)

	res, err := migrate.RunDesiredPartitions(t.Context(), pool, migrate.PartitionsRequest{Schema: schema, Desired: desired}, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ClassEnvironmental, res.Class)
	assert.Contains(t, res.Detail, "does not exist")
}

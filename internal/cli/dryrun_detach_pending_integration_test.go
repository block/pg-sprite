package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A partition left detach-pending by an interrupted concurrent detach is
// finished by the apply with DETACH PARTITION ... FINALIZE, not by the
// statement, which PostgreSQL would reject. The dry run reads the same
// state and plans that FINALIZE as the step, and the apply then finishes
// the detach.
func TestMigrateDryRunPlansTheFinalizeOfAPendingDetach(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := createTwoPartitionFixture(t, pool)
	leaveCLIDetachPending(t, pool, schema, "p1")

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p1", schema))
	cmd.DryRun = true
	cmd.JSON = true
	cmd.AllowDestructive = schema + ".p"
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.True(t, ps.Destructive)
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s FINALIZE",
		pgx.Identifier{schema, "p"}.Sanitize(), pgx.Identifier{schema, "p1"}.Sanitize())}, ps.ExecSQL,
		"the step the apply runs is the FINALIZE, not the statement")
	assert.Equal(t, planner.ExecutionAutocommit, ps.Execution)
	assert.True(t, detachPending(t, pool, schema, "p1"), "the dry run read the pending detach and did not finish it")

	cmd.DryRun = false
	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.False(t, partitionOf(t, pool, schema, "p1"), "the apply finished the detach")
}

// PostgreSQL detaches one partition of a table at a time, so with p1 left
// detach-pending the apply fails a detach of p2 before anything runs, with
// the code partition-detach-pending. The dry run reads the same state and
// ends in that same failed verdict and exit instead of planning a detach,
// for the statement as written with the schema and as written without it,
// which the dry run qualifies as the apply does.
func TestMigrateDryRunFailsADetachWhileAnotherPartitionIsPendingLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := createTwoPartitionFixture(t, pool)
	leaveCLIDetachPending(t, pool, schema, "p1")
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	q := u.Query()
	q.Set("options", "-csearch_path="+schema)
	u.RawQuery = q.Encode()

	// The table is qualified with the schema the search_path resolves; the
	// partition keeps the name it was given, which the same search_path
	// resolves when the step runs.
	for name, tc := range map[string]struct {
		url        string
		sql        string
		failedStep string
	}{
		"qualified": {url, fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p2", schema),
			fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p2 CONCURRENTLY", schema)},
		"unqualified": {u.String(), "ALTER TABLE p DETACH PARTITION p2",
			fmt.Sprintf("ALTER TABLE %s.p DETACH PARTITION p2 CONCURRENTLY", schema)},
	} {
		t.Run(name, func(t *testing.T) {
			assertDryRunFailsLikeApply(t, pool, schema, tc.url, tc.sql, tc.failedStep)
		})
	}
}

// assertDryRunFailsLikeApply runs sql against url as a dry run and then as
// the apply, each failing on p1's pending detach at failedStep, and asserts
// the dry run's verdict is the apply's.
func assertDryRunFailsLikeApply(t *testing.T, pool *pgxpool.Pool, schema, url, sql, failedStep string) {
	t.Helper()
	run := func(dry bool) verdict.Verdict {
		cmd := newMigrateCmd(url, sql)
		cmd.DryRun = dry
		cmd.JSON = true
		cmd.AllowDestructive = schema + ".p"
		var out strings.Builder
		runErr := cmd.run(t.Context(), &out)
		require.ErrorIs(t, runErr, executor.ErrPartitionDetachPending)
		require.False(t, errors.Is(runErr, verdict.ErrRefused), "a failed verdict exits 1, not with the refusal code")
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		return v
	}
	dryRun, applied := run(true), run(false)

	assert.Equal(t, verdict.OutcomeFailed, dryRun.Outcome)
	assert.Equal(t, string(executor.CodePartitionDetachPending), dryRun.Code)
	assert.Equal(t, 1, dryRun.FailedStep)
	assert.Empty(t, dryRun.ExecutedSQL, "nothing ran")
	assert.Equal(t, applied, dryRun, "the dry run must report the failure the apply reports")
	assert.Equal(t, schema+".p", dryRun.Table, "the verdict names the table the search_path resolves")
	assert.Equal(t, failedStep, dryRun.FailedStepSQL, "the failed step is the detach on the resolved table")
	assert.True(t, partitionOf(t, pool, schema, "p2"), "nothing ran on p2")
}

// A partition already detached, a table of its own with the table's
// columns, is one the apply's detach finds finished and runs nothing for.
// The dry run does not read that state into the plan: it plans the
// concurrent detach unchanged, with no FINALIZE and no failure.
func TestMigrateDryRunOfAnAlreadyDetachedPartitionPlansTheDetachUnchanged(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := createTwoPartitionFixture(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %[1]s.p
			DETACH PARTITION %[1]s.p1`, schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p1", schema))
	cmd.DryRun = true
	cmd.JSON = true
	cmd.AllowDestructive = schema + ".p"
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p1 CONCURRENTLY", schema)}, ps.ExecSQL,
		"the planned step is the concurrent detach, not a FINALIZE")
	assert.False(t, partitionOf(t, pool, schema, "p1"))
}

// createTwoPartitionFixture creates p, range-partitioned on id, with the
// partitions p1 and p2.
func createTwoPartitionFixture(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.p (
			id int,
			v text
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.p1 PARTITION OF %[1]s.p FOR VALUES FROM (0) TO (100);
		CREATE TABLE %[1]s.p2 PARTITION OF %[1]s.p FOR VALUES FROM (100) TO (200)`, schema))
	require.NoError(t, err)
	return schema
}

// leaveCLIDetachPending leaves schema.partition detach-pending under
// schema.p: a concurrent detach run directly on a session of its own, with
// a short lock_timeout, commits its first transaction and then gives up
// waiting for a transaction that read p and stays open past the timeout.
func leaveCLIDetachPending(t *testing.T, pool *pgxpool.Pool, schema, partition string) {
	t.Helper()
	reader, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer reader.Release()
	_, err = reader.Exec(t.Context(), "BEGIN")
	require.NoError(t, err)
	_, err = reader.Exec(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.p", schema))
	require.NoError(t, err)

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "SET lock_timeout = '300ms'")
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), fmt.Sprintf(
		"ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.%[2]s CONCURRENTLY", schema, partition))
	require.Error(t, err, "the reader outlasts the lock_timeout")
	_, err = conn.Exec(t.Context(), "RESET lock_timeout")
	require.NoError(t, err)

	_, err = reader.Exec(context.WithoutCancel(t.Context()), "COMMIT")
	require.NoError(t, err)
	require.True(t, detachPending(t, pool, schema, partition), "the setup leaves the partition detach-pending")
}

// detachPending reports whether schema.partition is a detach-pending
// partition of its table.
func detachPending(t *testing.T, pool *pgxpool.Pool, schema, partition string) bool {
	t.Helper()
	var pending bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT inhdetachpending
		  FROM pg_inherits
		 WHERE inhrelid = (quote_ident($1) || '.' || quote_ident($2))::regclass`,
		schema, partition).Scan(&pending))
	return pending
}

// partitionOf reports whether schema.partition is still in p's partition
// tree, detach-pending or not.
func partitionOf(t *testing.T, pool *pgxpool.Pool, schema, partition string) bool {
	t.Helper()
	var attached bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT EXISTS (
		       SELECT 1
		         FROM pg_inherits
		        WHERE inhrelid = (quote_ident($1) || '.' || quote_ident($2))::regclass
		          AND inhparent = (quote_ident($1) || '.p')::regclass)`,
		schema, partition).Scan(&attached))
	return attached
}

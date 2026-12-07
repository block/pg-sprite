package cli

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
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// seedUnfinishedUniqueBuild creates a list-partitioned events table with two
// partitions and leaves what a partitioned unique index build killed after
// its first partition leaves: the parent's index created ON ONLY, events_eu's
// index built and attached, and events_us with none, so the parent's index is
// invalid. It returns the connection URL, a pool, and the schema.
func seedUnfinishedUniqueBuild(t *testing.T) (string, *pgxpool.Pool, string) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
		    id     bigint NOT NULL,
		    region text   NOT NULL,
		    ref    text   NOT NULL
		) PARTITION BY LIST (region);
		CREATE TABLE %[1]s.events_eu PARTITION OF %[1]s.events FOR VALUES IN ('eu');
		CREATE TABLE %[1]s.events_us PARTITION OF %[1]s.events FOR VALUES IN ('us');

		CREATE UNIQUE INDEX events_region_ref_key ON ONLY %[1]s.events (region, ref);
		CREATE UNIQUE INDEX events_eu_region_ref_key ON %[1]s.events_eu (region, ref);
		ALTER INDEX %[1]s.events_region_ref_key ATTACH PARTITION %[1]s.events_eu_region_ref_key;`, schema))
	require.NoError(t, err)
	return url, pool, schema
}

// pg-sprite migrate --alter "DROP INDEX events_region_ref_key"
// --allow-destructive SCHEMA.events, on the invalid leftover of a killed
// unique partitioned build, runs the proven drop with no --accept-blocking
// and exits 0. Its dry run forecasts that drop: an executable plan whose one
// statement runs as itself with the unfinished-partitioned-index-drop
// execution. Afterwards a partition created on the table accepts a duplicate
// key, which the leftover's clone would have rejected.
func TestMigrateDropsAnUnfinishedPartitionedIndexBuildsLeftover(t *testing.T) {
	url, pool, schema := seedUnfinishedUniqueBuild(t)
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)

	dry := newMigrateCmd(url, drop)
	dry.AllowDestructive = schema + ".events"
	report := dryRunPlanOf(t, dry)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.True(t, report.Statements[0].Destructive)
	assert.Equal(t, []string{drop}, report.Statements[0].ExecSQL)
	assert.Equal(t, planner.ExecutionUnfinishedPartitionedIndexDrop, report.Statements[0].Execution)
	assert.True(t, cliIndexExists(t, pool, schema, "events_region_ref_key"), "a dry run drops nothing")

	cmd := newMigrateCmd(url, drop)
	cmd.AllowDestructive = schema + ".events"
	v, err := runMigrate(t, cmd)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.True(t, v.AllowedDestructive)
	assert.False(t, v.BlockingPassthrough)
	assert.False(t, cliIndexExists(t, pool, schema, "events_region_ref_key"))
	assert.False(t, cliIndexExists(t, pool, schema, "events_eu_region_ref_key"), "the attached partition index goes with its parent")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_ap PARTITION OF %[1]s.events FOR VALUES IN ('ap');
		INSERT INTO %[1]s.events (id, region, ref) VALUES (1, 'ap', 'r1'), (2, 'ap', 'r1');`, schema))
	require.NoError(t, err, "a partition created after the drop takes no unique index from the parent")
}

// Without --allow-destructive the drop and its dry run end in the same
// destructive-change refusal, exit with the refusal code, and drop nothing.
func TestMigrateRefusesAnUnacknowledgedUnfinishedPartitionedIndexDrop(t *testing.T) {
	url, pool, schema := seedUnfinishedUniqueBuild(t)
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)

	applied, err := runMigrate(t, newMigrateCmd(url, drop))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.OutcomeRefused, applied.Outcome)
	assert.Equal(t, verdict.ReasonDestructiveChange, applied.Reason)
	assert.Equal(t, schema+".events", applied.Table)

	dry := newMigrateCmd(url, drop)
	dry.DryRun = true
	planned, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, applied.Reason, planned.Reason)
	assert.Equal(t, applied.Class, planned.Class)
	assert.Equal(t, applied.Table, planned.Table)
	assert.Equal(t, applied.Detail, planned.Detail)
	assert.True(t, cliIndexExists(t, pool, schema, "events_region_ref_key"), "a refusal drops nothing")
}

// While another session holds the table's advisory lock, as a running
// partitioned build does, the acknowledged drop fails with code
// table-lock-held, exits 1, and drops nothing.
func TestMigrateStopsTheUnfinishedIndexDropWhileTheTableLockIsHeld(t *testing.T) {
	url, pool, schema := seedUnfinishedUniqueBuild(t)
	lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

	cmd := newMigrateCmd(url, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema))
	cmd.AllowDestructive = schema + ".events"
	v, err := runMigrate(t, cmd)

	_, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "want a TableLockHeldError, got %v", err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	assert.True(t, cliIndexExists(t, pool, schema, "events_region_ref_key"), "nothing was dropped")
	assert.True(t, cliIndexExists(t, pool, schema, "events_eu_region_ref_key"), "nothing was dropped")
}

// A valid unique index on the same table keeps its refusal under
// --allow-destructive alone, in the run and the dry run alike: its plain
// drop still needs --accept-blocking.
func TestMigrateKeepsTheBlockingDropRefusalForAValidPartitionedIndex(t *testing.T) {
	url, pool, schema := seedUnfinishedUniqueBuild(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE UNIQUE INDEX events_region_id_key ON %s.events (region, id)`, schema))
	require.NoError(t, err)
	drop := fmt.Sprintf("DROP INDEX %s.events_region_id_key", schema)

	cmd := newMigrateCmd(url, drop)
	cmd.AllowDestructive = schema + ".events"
	applied, err := runMigrate(t, cmd)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, applied.Reason)
	assert.Equal(t, verdict.CauseParentConcurrentIndexDrop, applied.Cause)

	dry := newMigrateCmd(url, drop)
	dry.AllowDestructive = schema + ".events"
	dry.DryRun = true
	planned, err := runMigrate(t, dry)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, applied, planned, "the dry run must end in the apply's refusal")
	assert.True(t, cliIndexExists(t, pool, schema, "events_region_id_key"), "a refusal drops nothing")
}

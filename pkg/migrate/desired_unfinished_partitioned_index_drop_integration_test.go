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
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// eventsWithoutRefKey is the desired file for the events table once the
// operator rolls back the unique index a killed build left behind.
const eventsWithoutRefKey = `CREATE TABLE events (
    id     bigint NOT NULL,
    region text   NOT NULL,
    ref    text   NOT NULL
) PARTITION BY LIST (region);`

// eventsWithRefKey is the desired file that still declares the index.
const eventsWithRefKey = `CREATE TABLE events (
    id     bigint NOT NULL,
    region text   NOT NULL,
    ref    text   NOT NULL
) PARTITION BY LIST (region);
CREATE UNIQUE INDEX events_region_ref_key ON events (region, ref);`

// seedEventsWithUnfinishedRefKey creates a list-partitioned events table with
// two partitions and leaves what a partitioned unique index build killed after
// its first partition leaves: the parent's index created ON ONLY, events_eu's
// index built and attached, and events_us with none, so the parent's index is
// invalid. It returns the pool, the connection URL, and the schema.
func seedEventsWithUnfinishedRefKey(t *testing.T) (*pgxpool.Pool, string, string) {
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
	require.Equal(t, 2, kindIndexCount(t, pool, schema), "the parent's invalid index and events_eu's attached one")
	return pool, url, schema
}

// unfinishedDropOptions is a run policy wired to the table lock's
// connection, with the brief budget the drop runs under.
func unfinishedDropOptions(url string) migrate.Options {
	opts := blockingDropOptions()
	opts.Connection = dbconn.Config{URL: url}
	return opts
}

// A desired file that no longer declares the index plans the drop of the
// killed build's invalid leftover as an executable, destructive statement with
// the unfinished-partitioned-index-drop execution, not the refused blocking
// drop, and the pinned run drops it with no --accept-blocking. The parent's
// index and events_eu's attached index are gone, the plan converges, and a
// partition created afterwards accepts the duplicate the leftover's clone
// would have rejected.
func TestRunDesiredDropsAnUnfinishedPartitionedIndexBuildsLeftover(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	table := schema + ".events"
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)
	assert.Equal(t, drop, ps.SQL)
	assert.Equal(t, schemadiff.ChangeDropIndex, ps.Kind)
	assert.True(t, ps.Destructive, "the drop removes the partition index attached under the leftover")
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.Equal(t, []string{drop}, ps.ExecSQL)
	assert.Equal(t, planner.ExecutionUnfinishedPartitionedIndexDrop, ps.Execution)
	assert.Equal(t, router.DispositionExecute, report.Disposition)

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, eventsWithoutRefKey),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
	}, unfinishedDropOptions(url))

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	require.NotNil(t, res.Convergence)
	assert.Equal(t, migrate.ConvergenceVerified, res.Convergence.Status)
	require.Len(t, res.Verdicts, 1)
	v := res.Verdicts[0]
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.AllowedDestructive)
	assert.False(t, v.BlockingPassthrough, "no blocking lock was accepted")
	assert.Equal(t, []string{drop}, v.ExecutedSQL)
	assert.Zero(t, kindIndexCount(t, pool, schema), "the parent's index and events_eu's attached index are gone")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_ap PARTITION OF %[1]s.events FOR VALUES IN ('ap');
		INSERT INTO %[1]s.events (id, region, ref) VALUES (1, 'ap', 'r1'), (2, 'ap', 'r1');`, schema))
	require.NoError(t, err, "a partition created after the drop takes no unique index from the parent")
}

// While another session holds the table's advisory lock, as a partitioned
// index build does for its whole run, the run stops at the drop with code
// table-lock-held and the holder named, and nothing is dropped.
func TestRunDesiredStopsTheUnfinishedIndexDropWhileTheTableLockIsHeld(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	table := schema + ".events"
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)
	lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, eventsWithoutRefKey),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
	}, unfinishedDropOptions(url))

	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "want a TableLockHeldError, got %v", err)
	assert.Equal(t, lock.BackendPID(), held.Holder.PID)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, string(executor.CodeTableLockHeld), res.Verdicts[0].Code)
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "nothing was dropped")
}

// A desired file that still declares the index keeps the plan it had: the
// same CREATE UNIQUE INDEX, which the partitioned index build resumes from
// the leftover, and no drop.
func TestPlanResumesAnUnfinishedPartitionedIndexTheFileStillDeclares(t *testing.T) {
	pool, _, schema := seedEventsWithUnfinishedRefKey(t)

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithRefKey)})

	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, schemadiff.ChangeCreateIndex, ps.Kind)
	assert.False(t, ps.Destructive)
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.Equal(t, planner.ExecutionPartitionedIndexBuild, ps.Execution)
}

// On a plain table an invalid index may be a concurrent build still running,
// so the diff never drops it: a desired file that no longer declares it plans
// nothing and reports the entry as an invalid-index-undeclared advisory.
func TestPlanNeverDropsAPlainTablesInvalidIndex(t *testing.T) {
	pool, _, schema := seedEventsWithUnfinishedRefKey(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.accounts (
		    id  bigint PRIMARY KEY,
		    ref text NOT NULL
		);
		INSERT INTO %[1]s.accounts VALUES (1, 'r1'), (2, 'r1');`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE UNIQUE INDEX CONCURRENTLY accounts_ref_key ON %s.accounts (ref)`, schema))
	require.Error(t, err, "the duplicate refs fail the build and leave its invalid index")

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, `CREATE TABLE accounts (
    id  bigint PRIMARY KEY,
    ref text NOT NULL
);`)})

	require.NoError(t, err)
	assert.Empty(t, report.Statements)
	assert.Equal(t, []schemadiff.Advisory{{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "accounts_ref_key"}}, report.Advisories)
}

// A desired file that declares the killed build's index under the same name
// with another definition redefines it rather than rolling it back, so its
// drop keeps the refused blocking drop and needs --accept-blocking: the
// proven drop is only for a leftover the file no longer declares. The plan
// drops the leftover and then builds the new definition.
func TestPlanKeepsTheBlockingDropForARedefinedUnfinishedPartitionedIndex(t *testing.T) {
	pool, _, schema := seedEventsWithUnfinishedRefKey(t)
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, `CREATE TABLE events (
    id     bigint NOT NULL,
    region text   NOT NULL,
    ref    text   NOT NULL
) PARTITION BY LIST (region);
CREATE UNIQUE INDEX events_region_ref_key ON events (region, ref, id);`)})
	require.NoError(t, err)

	require.Len(t, report.Statements, 2)
	drop := report.Statements[0]
	assert.Equal(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema), drop.SQL)
	assert.Equal(t, planner.ExecutionBlockingIndexDrop, drop.Execution)
	assert.Equal(t, router.DispositionRefuse, drop.Disposition)
	assert.Equal(t, schemadiff.ChangeCreateIndex, report.Statements[1].Kind)
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
}

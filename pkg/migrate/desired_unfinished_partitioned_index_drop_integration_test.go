package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// An index build on a partition that does not hold the table's advisory
// lock, such as one an operator runs by hand, shows in
// pg_stat_progress_create_index: the run stops at the drop with code
// invalid-index-build-in-flight, naming that build's backend, before the
// drop queues for the partition's lock, and nothing is dropped.
func TestRunDesiredStopsTheUnfinishedPartitionedIndexDropWhileAPartitionIndexIsBuilding(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	table := schema + ".events"
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)

	build := testutil.HoldIndexBuild(t, pool, url, fmt.Sprintf(`
		CREATE UNIQUE INDEX CONCURRENTLY events_us_region_ref_key
		    ON %s.events_us (region, ref)`, schema))

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, eventsWithoutRefKey),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
	}, unfinishedDropOptions(url))

	invalid, ok := errors.AsType[*executor.InvalidIndexError](err)
	require.True(t, ok, "want an InvalidIndexError, got %v", err)
	require.ErrorIs(t, err, executor.ErrInvalidIndexBuildInFlight)
	assert.Equal(t, build.PID, invalid.BuilderPID)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, string(executor.CodeInvalidIndexBuildInFlight), res.Verdicts[0].Code)
	assert.Equal(t, 3, kindIndexCount(t, pool, schema),
		"nothing was dropped: the parent's index and events_eu's stand beside the manual build's own entry")
	build.Finish(t)

	// With the build finished, the stop has left the table's advisory lock
	// free, and a run planned afresh drops the leftover: the parent's index
	// and events_eu's attached one go, and events_us's own, built by hand
	// and never attached, stays.
	requireTableLockReleased(t, url, schema)
	report, err = diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)
	res, err = migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, eventsWithoutRefKey),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    table,
	}, unfinishedDropOptions(url))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	assert.False(t, indexExists(t, pool, schema, "events_region_ref_key"))
	assert.True(t, indexExists(t, pool, schema, "events_us_region_ref_key"))
}

// holdEventsShared opens a transaction that holds ACCESS SHARE on the events
// table, so the drop's ACCESS EXCLUSIVE request queues behind it, and returns
// it. A statement the holder runs in that transaction is granted ahead of the
// queued request, so the test can change the catalog after the run has
// derived its plan and before the drop reads the index under its lock.
func holdEventsShared(t *testing.T, pool *pgxpool.Pool, schema string) pgx.Tx {
	t.Helper()
	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) })
	_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.events IN ACCESS SHARE MODE`, schema))
	require.NoError(t, err)
	return holder
}

// unfinishedDropDoor is a front door that runs the drop of
// events_region_ref_key, the leftover seedEventsWithUnfinishedRefKey
// leaves, with the destructive acknowledgement naming the events table. It
// does on the test's goroutine what the door needs before the run, and
// returns the run, which a test may call on another goroutine.
type unfinishedDropDoor func(t *testing.T, pool *pgxpool.Pool, schema string) func(opts migrate.Options) dropRun

// dropRun is what a front door's run of the drop returned: the run's
// outcome, the verdict of each statement it ran, and its error.
type dropRun struct {
	outcome  verdict.Outcome
	verdicts []verdict.Verdict
	err      error
}

// alterDrop is the imperative door, the run migrate --alter takes:
//
//	DROP INDEX <schema>.events_region_ref_key
//
// as one statement through migrate.Run, the call migrate --alter and
// library importers make. The tests stop at migrate.Run: the command line's
// mapping of a verdict to an exit code is tested in internal/cli through
// other stops.
func alterDrop(t *testing.T, pool *pgxpool.Pool, schema string) func(migrate.Options) dropRun {
	t.Helper()
	st := parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema))
	return func(opts migrate.Options) dropRun {
		opts.AllowDestructive = schema + ".events"
		v, err := migrate.Run(t.Context(), pool, st, opts)
		return dropRun{outcome: v.Outcome, verdicts: []verdict.Verdict{v}, err: err}
	}
}

// desiredDrop is the desired-state door: migrate.RunDesired of
// eventsWithoutRefKey, pinned to the plan derived from it now.
func desiredDrop(t *testing.T, pool *pgxpool.Pool, schema string) func(migrate.Options) dropRun {
	t.Helper()
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)
	desired := parseDesired(t, eventsWithoutRefKey)
	return func(opts migrate.Options) dropRun {
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:              schema,
			Desired:             desired,
			ExpectedFingerprint: report.Fingerprint,
			AllowDestructive:    schema + ".events",
		}, opts)
		return dropRun{outcome: res.Outcome, verdicts: res.Verdicts, err: err}
	}
}

// runDropQueuedBehind starts door's run of the drop and returns once its
// ACCESS EXCLUSIVE request on the events table waits on holder. The lock
// budget is long enough for the test to change the catalog in holder's
// transaction meanwhile.
func runDropQueuedBehind(t *testing.T, pool *pgxpool.Pool, url, schema string, holder pgx.Tx, door unfinishedDropDoor) <-chan dropRun {
	t.Helper()
	run := door(t, pool, schema)
	opts := unfinishedDropOptions(url)
	opts.Budget.Brief = executor.Budget{LockTimeout: unfinishedDropWaitDeadline, StatementTimeout: time.Minute}
	done := make(chan dropRun, 1)
	go func() { done <- run(opts) }()
	require.Eventually(t, func() bool {
		blocked, err := testutil.BlockedBy(t.Context(), pool, holder.Conn().PgConn().PID())
		return err == nil && blocked
	}, unfinishedDropWaitDeadline, 20*time.Millisecond, "the drop's table lock request must be waiting on the holder")
	return done
}

// unfinishedDropWaitDeadline bounds each wait in these tests for a session
// to reach a lock wait, and the lock budget of a drop queued behind one.
const unfinishedDropWaitDeadline = 30 * time.Second

// requireTableLockReleased requires the table's advisory lock to be free,
// as a stopped run must leave it, so the next run on the table is not
// refused with table-lock-held.
func requireTableLockReleased(t *testing.T, url, schema string) {
	t.Helper()
	lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, schema, "events")
	require.NoError(t, err, "the stopped run released the table's advisory lock")
	require.NoError(t, lock.Release(context.WithoutCancel(t.Context())))
}

// An ACCESS SHARE holder that never commits keeps the drop's ACCESS
// EXCLUSIVE request waiting past the brief lock budget (200ms here): the
// run refuses with the lock-budget cause, nothing is dropped, and the run
// leaves the table's advisory lock free.
func TestRunDesiredRefusesTheUnfinishedPartitionedIndexDropWhenTheTableLockIsNotGranted(t *testing.T) {
	refusesTheDropWhenTheTableLockIsNotGranted(t, desiredDrop)
}

// refusesTheDropWhenTheTableLockIsNotGranted is the lock-budget refusal of
// the drop through door.
func refusesTheDropWhenTheTableLockIsNotGranted(t *testing.T, door unfinishedDropDoor) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	run := door(t, pool, schema)
	holdEventsShared(t, pool, schema)

	got := run(unfinishedDropOptions(url))

	require.NoError(t, got.err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, got.outcome)
	require.Len(t, got.verdicts, 1)
	v := got.verdicts[0]
	assert.Equal(t, verdict.ReasonBudgetExceeded, v.Reason)
	assert.Equal(t, verdict.CauseLockBudget, v.Cause)
	assert.True(t, v.AllowedDestructive)
	assert.Empty(t, v.ExecutedSQL)
	assert.Contains(t, v.Detail, "nothing was executed", "the operator is told the drop did not run")
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "nothing was dropped")
	requireTableLockReleased(t, url, schema)
}

// A build killed after it built both partitions' indexes and attached only
// events_eu's leaves:
//
//	CREATE UNIQUE INDEX events_region_ref_key ON ONLY events (region, ref);
//	CREATE UNIQUE INDEX events_eu_region_ref_key ON events_eu (region, ref);
//	CREATE UNIQUE INDEX events_us_region_ref_key ON events_us (region, ref);
//	ALTER INDEX events_region_ref_key ATTACH PARTITION events_eu_region_ref_key;
//
// The drop takes the parent's index and events_eu's, attached under it.
// events_us's index was built but never attached, so it is that
// partition's own index and stays, for the runbook to drop or keep.
func TestRunDesiredLeavesAnUnattachedPartitionIndexWhenItDropsTheLeftover(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE UNIQUE INDEX events_us_region_ref_key ON %s.events_us (region, ref)`, schema))
	require.NoError(t, err)
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, eventsWithoutRefKey)})
	require.NoError(t, err)

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:              schema,
		Desired:             parseDesired(t, eventsWithoutRefKey),
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    schema + ".events",
	}, unfinishedDropOptions(url))

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	assert.False(t, indexExists(t, pool, schema, "events_region_ref_key"))
	assert.False(t, indexExists(t, pool, schema, "events_eu_region_ref_key"), "attached under the leftover, it goes with it")
	assert.True(t, indexExists(t, pool, schema, "events_us_region_ref_key"), "built, never attached: it stays")
}

// A build that attaches the last partition's index after the run derived its
// plan turns the index valid: it is no longer an unfinished build's leftover.
// The drop reads it again under the table's lock, so the run stops with code
// dropped-index-drift and the now complete index stands.
func TestRunDesiredStopsTheUnfinishedPartitionedIndexDropOfAnIndexThatTurnedValid(t *testing.T) {
	stopsTheDropOfAnIndexThatTurnedValid(t, desiredDrop)
}

// stopsTheDropOfAnIndexThatTurnedValid is the drift stop of the drop
// through door, for an index a build finished while the drop queued for
// the table's lock.
func stopsTheDropOfAnIndexThatTurnedValid(t *testing.T, door unfinishedDropDoor) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	holder := holdEventsShared(t, pool, schema)
	done := runDropQueuedBehind(t, pool, url, schema, holder, door)

	_, err := holder.Exec(t.Context(), fmt.Sprintf(`
		CREATE UNIQUE INDEX events_us_region_ref_key ON %[1]s.events_us (region, ref);
		ALTER INDEX %[1]s.events_region_ref_key ATTACH PARTITION %[1]s.events_us_region_ref_key;`, schema))
	require.NoError(t, err)
	require.NoError(t, holder.Commit(t.Context()))
	got := <-done

	require.ErrorIs(t, got.err, executor.ErrDroppedIndexDrift)
	assert.Equal(t, verdict.OutcomeFailed, got.outcome)
	require.Len(t, got.verdicts, 1)
	assert.Equal(t, string(executor.CodeDroppedIndexDrift), got.verdicts[0].Code)
	assert.Contains(t, got.verdicts[0].Detail, "nothing was dropped on "+schema+".events", "the operator is told which table was left as it was")
	assert.Equal(t, 3, kindIndexCount(t, pool, schema), "nothing was dropped: the parent's index and both partitions' stand")
}

// A partition's index attached under the leftover that becomes that
// partition's replica identity after the run derived its plan would go with
// the leftover, leaving the partition with no identity to key UPDATE and
// DELETE on. The drop reads the identity again under the table's lock and
// refuses it as a capability boundary, with nothing dropped.
func TestRunDesiredRefusesTheUnfinishedPartitionedIndexDropOfAReplicaIdentityIndex(t *testing.T) {
	refusesTheDropOfAReplicaIdentityIndex(t, desiredDrop)
}

// refusesTheDropOfAReplicaIdentityIndex is the replica identity refusal of
// the drop through door, for an identity set while the drop queued for the
// table's lock.
func refusesTheDropOfAReplicaIdentityIndex(t *testing.T, door unfinishedDropDoor) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	holder := holdEventsShared(t, pool, schema)
	done := runDropQueuedBehind(t, pool, url, schema, holder, door)

	_, err := holder.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %s.events_eu REPLICA IDENTITY USING INDEX events_eu_region_ref_key`, schema))
	require.NoError(t, err)
	require.NoError(t, holder.Commit(t.Context()))
	got := <-done

	require.NoError(t, got.err)
	assert.Equal(t, verdict.OutcomeRefused, got.outcome)
	require.Len(t, got.verdicts, 1)
	v := got.verdicts[0]
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.True(t, v.AllowedDestructive)
	assert.Empty(t, v.ExecutedSQL)
	assert.Contains(t, v.Detail, "events_eu_region_ref_key", "the operator is told which partition's identity the drop would take")
	assert.Contains(t, v.Detail, "replica identity")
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

package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The operator's obvious rollback of a killed unique partitioned build,
//
//	DROP INDEX events_region_ref_key
//
// runs as the proven drop of the build's invalid leftover, under
// --allow-destructive alone: no --accept-blocking, since the drop holds the
// tree's lock for the catalog change only. The parent's index and events_eu's
// attached index are gone, the verdict is the online-safe executed outcome,
// and a partition created afterwards accepts the duplicate the leftover's
// clone would have rejected.
func TestRunDropsAnUnfinishedPartitionedIndexBuildsLeftover(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	table := schema + ".events"
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = table

	v, err := migrate.Run(t.Context(), pool, parseOne(t, drop), opts)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, table, v.Table)
	assert.True(t, v.AllowedDestructive)
	assert.False(t, v.BlockingPassthrough, "no blocking lock was accepted")
	assert.Equal(t, []string{fmt.Sprintf(`DROP INDEX "%s"."events_region_ref_key"`, schema)}, v.ExecutedSQL,
		"the executed SQL is the statement the drop ran, the index named by its resolved schema")
	assert.Zero(t, kindIndexCount(t, pool, schema), "the parent's index and events_eu's attached index are gone")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_ap PARTITION OF %[1]s.events FOR VALUES IN ('ap');
		INSERT INTO %[1]s.events (id, region, ref) VALUES (1, 'ap', 'r1'), (2, 'ap', 'r1');`, schema))
	require.NoError(t, err, "a partition created after the drop takes no unique index from the parent")
}

// Without --allow-destructive the drop is refused destructive-change, with
// the evidence of the index's use, as every imperative index drop is, and
// nothing is dropped. The dry run's admission ends in the same refusal.
func TestRunRefusesAnUnacknowledgedUnfinishedPartitionedIndexDrop(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	st := parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema))

	v, err := migrate.Run(t.Context(), pool, st, unfinishedDropOptions(url))

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonDestructiveChange, v.Reason)
	assert.Equal(t, schema+".events", v.Table)
	require.NotNil(t, v.IndexUsage)
	assert.True(t, v.IndexUsage.Unique)
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "a refusal drops nothing")

	_, planned, refused, err := migrate.PlanUnfinishedPartitionedIndexDrop(t.Context(), pool, st, unfinishedDropOptions(url))
	require.NoError(t, err)
	require.True(t, refused)
	assert.Equal(t, v.Reason, planned.Reason)
	assert.Equal(t, v.Class, planned.Class)
	assert.Equal(t, v.Table, planned.Table)
}

// While another session holds the table's advisory lock, as a partitioned
// index build does for its whole run, the drop fails with code
// table-lock-held and the holder named, and nothing is dropped.
func TestRunStopsTheUnfinishedIndexDropWhileTheTableLockIsHeld(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"
	lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)), opts)

	held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, ok, "want a TableLockHeldError, got %v", err)
	assert.Equal(t, lock.BackendPID(), held.Holder.PID)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	assert.True(t, v.AllowedDestructive)
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "nothing was dropped")
}

// The dry run's plan of the acknowledged drop carries the statement as an
// executable, destructive, native statement whose one step is itself with
// the unfinished-partitioned-index-drop execution, the plan a desired-state
// run carries for the same index, against the index's table.
func TestPlanUnfinishedPartitionedIndexDropForecastsTheProvenDrop(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"

	report, _, refused, err := migrate.PlanUnfinishedPartitionedIndexDrop(t.Context(), pool, parseOne(t, drop), opts)

	require.NoError(t, err)
	require.False(t, refused)
	assert.Equal(t, plan.SourceAlter, report.Source)
	assert.Equal(t, schema, report.Schema)
	assert.Equal(t, "events", report.Table)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Equal(t, report.ComputeFingerprint(), report.Fingerprint)
	require.Len(t, report.Statements, 1)
	ps := report.Statements[0]
	assert.Equal(t, drop, ps.SQL)
	assert.True(t, ps.Destructive)
	assert.Equal(t, planner.RouteNative, ps.Route)
	assert.Equal(t, router.DispositionExecute, ps.Disposition)
	assert.Equal(t, []string{drop}, ps.ExecSQL)
	assert.Equal(t, planner.ExecutionUnfinishedPartitionedIndexDrop, ps.Execution)
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "a dry run drops nothing")
}

// A valid unique index on the same table keeps the refusal it always had:
// PostgreSQL has no concurrent drop for it and no build left it behind, so
// --allow-destructive alone does not run its plain drop, which still needs
// --accept-blocking.
func TestRunKeepsTheBlockingDropRefusalForAValidPartitionedIndex(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE UNIQUE INDEX events_region_id_key ON %s.events (region, id)`, schema))
	require.NoError(t, err)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_id_key", schema)), opts)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, v.Reason)
	assert.Equal(t, verdict.CauseParentConcurrentIndexDrop, v.Cause)
	assert.Contains(t, v.Detail, "--accept-blocking "+schema+".events")
	assert.True(t, indexExists(t, pool, schema, "events_region_id_key"), "a refusal executes nothing")
}

// DROP INDEX CONCURRENTLY of the leftover is refused with the
// partitioned-parent cause, since PostgreSQL rejects it, and its detail names
// the plain drop under --allow-destructive, not --accept-blocking.
func TestRunRefusesTheConcurrentDropOfAnUnfinishedPartitionedIndex(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX CONCURRENTLY %s.events_region_ref_key", schema)), opts)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, v.Reason)
	assert.Equal(t, verdict.CauseParentConcurrentIndexDrop, v.Cause)
	assert.Contains(t, v.Detail, "--allow-destructive "+schema+".events")
	assert.NotContains(t, v.Detail, "--accept-blocking")
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "a refusal drops nothing")
}

// An --accept-blocking the drop does not need is still checked: naming
// another table is an acknowledgement mismatch that drops nothing, and naming
// the index's table takes the proven drop, which ends executed (exit 0), not
// in the blocking passthrough the flag would select for a valid index.
func TestRunTakesTheProvenDropWhenAcceptBlockingNamesTheTable(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	table := schema + ".events"
	drop := fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = table

	opts.AcceptBlocking = schema + ".other"
	_, err := migrate.Run(t.Context(), pool, parseOne(t, drop), opts)
	var mismatch *migrate.AcknowledgementMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, table, mismatch.Table)
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "a mismatched acknowledgement drops nothing")

	opts.AcceptBlocking = table
	v, err := migrate.Run(t.Context(), pool, parseOne(t, drop), opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.False(t, v.BlockingPassthrough, "the proven drop runs, not the accepted blocking drop")
	assert.Zero(t, kindIndexCount(t, pool, schema), "the parent's index and events_eu's attached index are gone")
}

// DROP INDEX ... CASCADE of the leftover is not the proven drop, which drops
// the index and nothing else. The gate refuses it before reading the
// catalog, as it refuses every cascading index drop, with no safer idiom to
// resubmit, and nothing is dropped.
func TestRunRefusesTheCascadeDropOfAnUnfinishedPartitionedIndex(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key CASCADE", schema)), opts)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
	assert.Empty(t, v.SaferIdiom, "the concurrent drop does not accept CASCADE")
	assert.Equal(t, 2, kindIndexCount(t, pool, schema), "a refusal drops nothing")
}

// An index build on a partition that does not hold the table's advisory
// lock, such as one an operator runs by hand, stops the drop with code
// invalid-index-build-in-flight before it queues for the partition's lock,
// and nothing is dropped.
func TestRunStopsTheUnfinishedIndexDropWhileAPartitionIndexIsBuilding(t *testing.T) {
	pool, url, schema := seedEventsWithUnfinishedRefKey(t)
	opts := unfinishedDropOptions(url)
	opts.AllowDestructive = schema + ".events"

	build := testutil.HoldIndexBuild(t, pool, url, fmt.Sprintf(`
		CREATE UNIQUE INDEX CONCURRENTLY events_us_region_ref_key
		    ON %s.events_us (region, ref)`, schema))

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX %s.events_region_ref_key", schema)), opts)

	invalid, ok := errors.AsType[*executor.InvalidIndexError](err)
	require.True(t, ok, "want an InvalidIndexError, got %v", err)
	require.ErrorIs(t, err, executor.ErrInvalidIndexBuildInFlight)
	assert.Equal(t, build.PID, invalid.BuilderPID)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeInvalidIndexBuildInFlight), v.Code)
	assert.True(t, indexExists(t, pool, schema, "events_region_ref_key"), "nothing was dropped")
	build.Finish(t)
}

// A build that attaches the last partition's index after Run admitted the
// drop and read the index's definition turns the index valid: it is no
// longer an unfinished build's leftover. The drop reads it again under the
// table's lock, so Run stops with code dropped-index-drift and the now
// complete index stands.
func TestRunStopsTheUnfinishedPartitionedIndexDropOfAnIndexThatTurnedValid(t *testing.T) {
	stopsTheDropOfAnIndexThatTurnedValid(t, alterDrop)
}

// A partition's index attached under the leftover that becomes that
// partition's replica identity after Run admitted the drop would go with the
// leftover. The drop reads the identity again under the table's lock, and
// Run refuses it as a capability boundary, with nothing dropped.
func TestRunRefusesTheUnfinishedPartitionedIndexDropOfAReplicaIdentityIndex(t *testing.T) {
	refusesTheDropOfAReplicaIdentityIndex(t, alterDrop)
}

// An ACCESS SHARE holder that never commits keeps the drop's ACCESS
// EXCLUSIVE request waiting past the brief lock budget: Run refuses with
// the lock-budget cause, nothing is dropped, and the table's advisory lock
// is left free.
func TestRunRefusesTheUnfinishedPartitionedIndexDropWhenTheTableLockIsNotGranted(t *testing.T) {
	refusesTheDropWhenTheTableLockIsNotGranted(t, alterDrop)
}

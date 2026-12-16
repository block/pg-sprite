package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// discardReaderReleaseAfter is how long after the shadow drop starts
// waiting the test lets the shadow's reader go: past the one-second lock
// timeout the discard is given, and short of the three-second default the
// drop would otherwise wait, so the outcome says which of the two bounded
// it.
const discardReaderReleaseAfter = 2 * time.Second

// The write fence removal waits outside the lock queue for a reader to
// leave for the discard's --lock-timeout, not the step's default, and
// stops without requesting its lock when the reader outlasts it. A run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// with --block-writes stops while it verifies, leaving the shadow, the
// write fence on orders, and its row. A reader then holds ACCESS SHARE on
// orders in an open transaction, which the fence removal's ACCESS
// EXCLUSIVE conflicts with, and discard runs with --lock-timeout 1s. The
// shadow, which no one reads, is dropped first; the fence removal then
// waits outside the lock queue, and the reader stays. After the discard's
// one second, well short of the three-second default, the discard stops
// partway (exit 1, not a refusal) with the lingering-holder error naming
// the reader, under the lock budget's code, which the report's cause
// names, the fence's lock never requested; the report names only the
// shadow, and the fence and the row still stand. Once the reader has
// ended, a second discard finishes.
func TestDiscardFenceRemovalWaitsOutsideTheQueueForItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	release := holdRelation(t, f, "orders")

	out, elapsed, err := discardTimed(t, f)
	var report discardReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout: %s", out)

	assertStoppedByLingeringReader(t, f, err, elapsed)
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a stop after a drop exits 1, not with the refusal code")
	assert.Equal(t, discardOutcomeStopped, report.Outcome)
	assert.Equal(t, discardCauseLockBudget, report.Cause, "the stop names the lock budget it ran out of")
	assert.Equal(t, stopped.ShadowTable, report.Shadow, "the shadow, which nothing read, was dropped first")
	assert.False(t, report.WriteFence, "the fence was not taken off")
	assert.Empty(t, report.RowPhase, "the row was not deleted")
	assert.False(t, f.relationPresent(t, stopped.ShadowTable))
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the fence stands")
	assert.Equal(t, "55006", fenced.Code)
	row, found := f.row(t)
	require.True(t, found, "the row stands for a second discard")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)

	release()
	report, err = runDiscardCmd(t, oneSecondDiscard(f))
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		RowPhase:      "verifying",
		WriteFence:    true,
	}, report, "the second discard drops what the first left: the fence and the row")
	require.NoError(t, f.insertOrder(t, 1001), "the source takes writes again")
	f.assertSourceUntouched(t, 1001)
}

// The shadow drop gives way to a session still reading the shadow within
// the discard's --lock-timeout, not the step's default. The same run as
// above stops while it verifies, and a reader holds ACCESS SHARE on the
// shadow in an open transaction, as a session the stopped run's host never
// closed would. The shadow drop is the discard's first step, and it
// requests its lock without first waiting outside the lock queue: it locks
// the shadow alone, so only such a session can hold it up and only readers
// of the shadow queue behind it. It waits in the queue for the reader, who
// lets go two seconds after that wait starts. Under the discard's one
// second the drop has already given up with the server's lock_timeout
// error, before anything was dropped, so the discard is refused (exit 2)
// under the lock budget's cause, and the shadow, the fence, and the row
// all stand; under the three-second default it would outlast the reader
// and drop everything. Once the reader has ended, a second discard
// drops all three.
func TestDiscardShadowDropGivesWayWithinItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	release := holdRelation(t, f, stopped.ShadowTable)

	out, err := discardWhileHeld(t, f, stopped.ShadowTable, release)

	assert.ErrorIs(t, err, verdict.ErrRefused, "a lock wait that ran out before any drop is refused, exit 2")
	var report discardReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout: %s", out)
	assert.Equal(t, discardOutcomeRefused, report.Outcome)
	assert.Equal(t, discardCauseLockBudget, report.Cause, "the refusal names the lock budget the drop ran out of")
	assert.Empty(t, report.Shadow, "nothing was dropped")
	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the shadow stands")
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the fence stands")
	assert.Equal(t, "55006", fenced.Code)
	row, found := f.row(t)
	require.True(t, found, "the row stands for a second discard")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)

	release()
	report, err = runDiscardCmd(t, oneSecondDiscard(f))
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		Shadow:        stopped.ShadowTable,
		RowPhase:      "verifying",
		WriteFence:    true,
	}, report, "the second discard drops the shadow, the fence, and the row")
	require.NoError(t, f.insertOrder(t, 1001), "the source takes writes again")
	f.assertSourceUntouched(t, 1001)
}

// A fence that no checkpoint row records waits outside the lock queue for
// the discard's --lock-timeout too: the discard drops it through its path
// for leftovers, not the recorded run's. The same run as above stops while
// it verifies and its row is then deleted, as an operator who removed it
// by hand leaves it, and a reader holds ACCESS SHARE on orders. The shadow
// is dropped first; the fence removal waits outside the lock queue, and
// the reader stays. After the discard's one second the discard stops with
// the lingering-holder error naming the reader, the fence's lock never
// requested, and the report names only the shadow, with the fence still
// standing. Once the reader has ended, a second discard drops the fence.
func TestDiscardOfAnUnrecordedFenceWaitsOutsideTheQueueForItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.deleteRows(t)
	release := holdRelation(t, f, "orders")

	out, elapsed, err := discardTimed(t, f)
	var report discardReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout: %s", out)

	assertStoppedByLingeringReader(t, f, err, elapsed)
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a stop after a drop exits 1, not with the refusal code")
	assert.Equal(t, discardOutcomeStopped, report.Outcome)
	assert.Equal(t, discardCauseLockBudget, report.Cause, "the stop names the lock budget it ran out of")
	assert.Equal(t, stopped.ShadowTable, report.Shadow, "the shadow, which nothing read, was dropped first")
	assert.False(t, report.WriteFence, "the fence was not taken off")
	assert.Empty(t, report.RowPhase, "there was no row to delete")
	assert.False(t, f.relationPresent(t, stopped.ShadowTable))
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the fence stands")
	assert.Equal(t, "55006", fenced.Code)

	release()
	report, err = runDiscardCmd(t, oneSecondDiscard(f))
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		WriteFence:    true,
	}, report, "the second discard drops the fence the first left")
	require.NoError(t, f.insertOrder(t, 1001), "the source takes writes again")
	f.assertSourceUntouched(t, 1001)
}

// holdRelation opens a session that reads the fixture's relation of the
// name in an open transaction, so it holds ACCESS SHARE on it until the
// returned release ends the transaction. Calling release again does
// nothing.
func holdRelation(t *testing.T, f discardFixture, name string) func() {
	t.Helper()
	reader, err := pgx.Connect(t.Context(), f.url)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close(context.WithoutCancel(t.Context()))) })
	_, err = reader.Exec(t.Context(), "BEGIN")
	require.NoError(t, err)
	_, err = reader.Exec(t.Context(), fmt.Sprintf(`
		SELECT count(*)
		FROM %s`, pgx.Identifier{f.schema, name}.Sanitize()))
	require.NoError(t, err)
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			_, err := reader.Exec(context.WithoutCancel(t.Context()), "ROLLBACK")
			assert.NoError(t, err, "end the reader's transaction")
		})
	}
}

// oneSecondDiscard is the discard of the fixture's table with
// --lock-timeout 1s and --json.
func oneSecondDiscard(f discardFixture) *DiscardCmd {
	return &DiscardCmd{
		DBFlags: DBFlags{
			URL: f.url,
			SessionFlags: SessionFlags{
				LockTimeout:      time.Second,
				StatementTimeout: 30 * time.Second,
			},
		},
		Table: f.table(),
		JSON:  true,
	}
}

// discardTimed runs oneSecondDiscard and returns its stdout, how long it
// ran, and its error.
func discardTimed(t *testing.T, f discardFixture) (string, time.Duration, error) {
	t.Helper()
	var out strings.Builder
	started := time.Now()
	err := oneSecondDiscard(f).run(t.Context(), &out)
	return out.String(), time.Since(started), err
}

// assertStoppedByLingeringReader checks that a discard that ran for
// elapsed stopped on err because the reader of orders outlasted the fence
// removal's wait outside the lock queue: the lingering-holder error naming
// orders, under the lock budget's code, with no answer from the server,
// since the fence's lock was never requested, and a wait of the
// one-second --lock-timeout rather than the three-second default.
func assertStoppedByLingeringReader(t *testing.T, f discardFixture, err error, elapsed time.Duration) {
	t.Helper()
	var holder *executor.LingeringHolderError
	require.ErrorAs(t, err, &holder, "the reader outlasted the fence removal's wait: %v", err)
	assert.Equal(t, f.schema+".orders", holder.Table)
	assert.GreaterOrEqual(t, holder.Watched, 500*time.Millisecond, "the wait watched the reader for most of the lock timeout")
	assert.Less(t, elapsed, dbconn.DefaultLockTimeout, "the wait lasted --lock-timeout, not the default")
	assert.Equal(t, executor.CodeBudgetLockExceeded, executor.OutcomeCode(err))
	assert.False(t, errors.As(err, new(*pgconn.PgError)), "the fence's lock was never requested, so the server never refused one")
}

// discardWhileHeld runs oneSecondDiscard while the reader of the fixture's
// relation of the name is let go discardReaderReleaseAfter after the
// discard is seen waiting for it, and returns the discard's stdout and
// error.
func discardWhileHeld(t *testing.T, f discardFixture, relation string, release func()) (string, error) {
	t.Helper()
	discardDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { releaseReaderOnceAwaited(t, f, relation, release, discardDone) })
	var out strings.Builder
	err := oneSecondDiscard(f).run(t.Context(), &out)
	close(discardDone)
	wg.Wait()
	return out.String(), err
}

// releaseReaderOnceAwaited calls release discardReaderReleaseAfter once a
// session is seen waiting for a lock on the fixture's relation of the name,
// or returns without calling it once discardDone is closed.
func releaseReaderOnceAwaited(t *testing.T, f discardFixture, relation string, release func(), discardDone <-chan struct{}) {
	const pollInterval = 10 * time.Millisecond
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	held := pgx.Identifier{f.schema, relation}.Sanitize()
	for {
		select {
		case <-discardDone:
			return
		case <-poll.C:
		}
		var awaited bool
		err := f.pool.QueryRow(t.Context(), `
			SELECT EXISTS (
				SELECT 1
				FROM pg_catalog.pg_locks
				WHERE locktype = 'relation'
				  AND relation = $1::regclass
				  AND NOT granted
			)`, held).Scan(&awaited)
		if !assert.NoError(t, err, "read the lock waits on %s", held) {
			return
		}
		if awaited {
			break
		}
	}
	select {
	case <-discardDone:
	case <-time.After(discardReaderReleaseAfter):
		release()
	}
}

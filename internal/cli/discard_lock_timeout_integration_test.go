package cli

import (
	"context"
	"encoding/json"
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
	"github.com/block/pg-sprite/pkg/verdict"
)

// discardReaderReleaseAfter is how long after the fence removal starts
// waiting the test lets the reader go: past the one-second lock timeout
// the discard is given, and short of the three-second default the removal
// would otherwise wait, so the outcome says which of the two bounded it.
const discardReaderReleaseAfter = 2 * time.Second

// The write fence removal gives way to a reader within the discard's
// --lock-timeout, not the step's default. A run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// with --block-writes stops while it verifies, leaving the shadow, the
// write fence on orders, and its row. A reader then holds ACCESS SHARE on
// orders in an open transaction, which the fence removal's ACCESS
// EXCLUSIVE has to wait for, and discard runs with --lock-timeout 1s. The
// shadow, which no one reads, is dropped first; the fence removal then
// waits, and the reader lets go two seconds after that wait starts. Under
// the discard's one second the removal has already given up with the
// server's lock_timeout error, so the discard stops partway (exit 1, not a
// refusal) naming only the shadow, with the fence and the row still
// standing; under the three-second default it would outlast the reader and
// drop everything. Once the reader has ended, a second discard finishes.
func TestDiscardFenceRemovalGivesWayWithinItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	release := holdRelation(t, f, "orders")

	out, err := discardWhileHeld(t, f, "orders", release)
	var report discardReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout: %s", out)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the fence removal stopped on the server's refusal: %v", err)
	assert.Equal(t, "55P03", pgErr.Code, "the fence removal gave up on its lock_timeout while the reader still held orders")
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a stop after a drop exits 1, not with the refusal code")
	assert.Equal(t, discardOutcomeStopped, report.Outcome)
	assert.Empty(t, report.Cause, "a lock timeout is a stop, not a refusal")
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
// closed would. The shadow drop is the discard's first step and waits for
// the reader, who lets go two seconds after that wait starts. Under the
// discard's one second the drop has already given up with the server's
// lock_timeout error, before anything was dropped, so the discard fails
// with no report (exit 1, not a refusal) and the shadow, the fence, and the
// row all stand; under the three-second default it would outlast the
// reader and drop everything. Once the reader has ended, a second discard
// drops all three.
func TestDiscardShadowDropGivesWayWithinItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	release := holdRelation(t, f, stopped.ShadowTable)

	out, err := discardWhileHeld(t, f, stopped.ShadowTable, release)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the shadow drop stopped on the server's refusal: %v", err)
	assert.Equal(t, "55P03", pgErr.Code, "the shadow drop gave up on its lock_timeout while the reader still held the shadow")
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a failure that is not a refusal exits 1")
	assert.Empty(t, out, "nothing was dropped, so no report is printed")
	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the shadow stands")
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the fence stands")
	assert.Equal(t, "55006", fenced.Code)
	row, found := f.row(t)
	require.True(t, found, "the row stands for a second discard")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)

	release()
	report, err := runDiscardCmd(t, oneSecondDiscard(f))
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

// A fence that no checkpoint row records gives way within the discard's
// --lock-timeout too: the discard drops it through its path for leftovers,
// not the recorded run's. The same run as above stops while it verifies and
// its row is then deleted, as an operator who removed it by hand leaves it,
// and a reader holds ACCESS SHARE on orders. The shadow is dropped first;
// the fence removal waits for the reader, who lets go two seconds after
// that wait starts. Under the discard's one second the removal has already
// given up, so the discard stops naming only the shadow, with the fence
// still standing; under the three-second default it would outlast the
// reader. Once the reader has ended, a second discard drops the fence.
func TestDiscardOfAnUnrecordedFenceGivesWayWithinItsLockTimeout(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.deleteRows(t)
	release := holdRelation(t, f, "orders")

	out, err := discardWhileHeld(t, f, "orders", release)
	var report discardReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), "stdout: %s", out)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the fence removal stopped on the server's refusal: %v", err)
	assert.Equal(t, "55P03", pgErr.Code, "the fence removal gave up on its lock_timeout while the reader still held orders")
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a stop after a drop exits 1, not with the refusal code")
	assert.Equal(t, discardOutcomeStopped, report.Outcome)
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
			URL:              f.url,
			LockTimeout:      time.Second,
			StatementTimeout: 30 * time.Second,
		},
		Table: f.table(),
		JSON:  true,
	}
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

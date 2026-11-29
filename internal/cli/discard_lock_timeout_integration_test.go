package cli

import (
	"context"
	"fmt"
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

	reader, err := pgx.Connect(t.Context(), f.url)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close(context.WithoutCancel(t.Context()))) })
	_, err = reader.Exec(t.Context(), "BEGIN")
	require.NoError(t, err)
	_, err = reader.Exec(t.Context(), fmt.Sprintf(`
		SELECT count(*)
		FROM %s.orders`, pgx.Identifier{f.schema}.Sanitize()))
	require.NoError(t, err)
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			_, err := reader.Exec(context.WithoutCancel(t.Context()), "ROLLBACK")
			assert.NoError(t, err, "end the reader's transaction")
		})
	}

	discardDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { releaseReaderOnceAwaited(t, f, release, discardDone) })
	report, err := runDiscardCmd(t, &DiscardCmd{
		DBFlags: DBFlags{
			URL:              f.url,
			LockTimeout:      time.Second,
			StatementTimeout: 30 * time.Second,
		},
		Table: f.table(),
		JSON:  true,
	})
	close(discardDone)
	wg.Wait()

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
	report, err = runDiscardCmd(t, &DiscardCmd{
		DBFlags: DBFlags{
			URL:              f.url,
			LockTimeout:      time.Second,
			StatementTimeout: 30 * time.Second,
		},
		Table: f.table(),
		JSON:  true,
	})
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

// releaseReaderOnceAwaited calls release discardReaderReleaseAfter once a
// session is seen waiting for a lock on the fixture's orders table, or
// returns without calling it once discardDone is closed.
func releaseReaderOnceAwaited(t *testing.T, f discardFixture, release func(), discardDone <-chan struct{}) {
	const pollInterval = 10 * time.Millisecond
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	orders := pgx.Identifier{f.schema, "orders"}.Sanitize()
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
			)`, orders).Scan(&awaited)
		if !assert.NoError(t, err, "read the lock waits on %s", orders) {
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

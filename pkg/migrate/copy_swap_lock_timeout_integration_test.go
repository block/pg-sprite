package migrate

import (
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// readerReleaseAfter is how long after the old-table drop starts waiting
// the test lets the reader go: past the one-second lock timeout the run is
// given, and short of the three-second default the drop would otherwise
// wait, so the outcome says which of the two bounded the drop.
const readerReleaseAfter = 2 * time.Second

// The drop of the retained source gives way to a reader within the run's
// lock timeout, not the step's default. A run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// dies right after its swap commits, leaving a cutover row and the old
// table under its _old name. A reader then holds ACCESS SHARE on the old
// table, which the drop's ACCESS EXCLUSIVE has to wait for, and the same
// statement is run again with a one-second lock timeout to finish the
// change. The reader lets go two seconds after the drop starts waiting:
// under the run's one second the drop has already given up with the
// server's lock_timeout error, so the run stops failed under the lock
// budget's code, budget-lock-exceeded, as a native step's lock wait does,
// and the row stays in cutover with the old table on the volume; under the
// three-second default the drop would outlast the reader and the run
// would finish. The drop is not a cutover attempt, so the verdict reports
// no attempts.
func TestCopyAndSwapOldTableDropGivesWayWithinTheRunsLockTimeout(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	st, err := statement.ParseOne(f.inSchema(`ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`))
	require.NoError(t, err)
	f.crashAfterSwap(t, st, f.options())

	old := pgx.Identifier{f.schema, schemachange.OldName(f.schema, "orders")}.Sanitize()
	reader := newHeldTx()
	t.Cleanup(func() { reader.release(t) })
	reader.open(t.Context(), f, `SELECT count(*) FROM `+old)
	reader.wait(t)

	runDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { releaseOnceLockAwaited(t, f, reader, old, runDone) })

	opts := f.options()
	opts.CopySwap.LockTimeout = time.Second
	v, err := Run(t.Context(), f.pool, st, opts)
	close(runDone)
	wg.Wait()

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the drop stopped on the server's refusal: %v", err)
	assert.Equal(t, "55P03", pgErr.Code, "the drop gave up on its lock_timeout while the reader still held the old table")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	assert.Zero(t, v.Attempts, "the drop made no cutover attempt")
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t).Phase, "the row stays at cutover for the next run to finish")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the old table was not dropped")
}

// releaseOnceLockAwaited lets the reader go readerReleaseAfter once a
// session is seen waiting for a lock on relation, or returns without
// releasing it once runDone is closed.
func releaseOnceLockAwaited(t *testing.T, f copySwapFixture, reader *heldTx, relation string, runDone <-chan struct{}) {
	const pollInterval = 10 * time.Millisecond
	poll := time.NewTicker(pollInterval)
	defer poll.Stop()
	for {
		select {
		case <-runDone:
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
			)`, relation).Scan(&awaited)
		if !assert.NoError(t, err, "read the lock waits on %s", relation) {
			return
		}
		if awaited {
			break
		}
	}
	select {
	case <-runDone:
	case <-time.After(readerReleaseAfter):
		reader.release(t)
	}
}

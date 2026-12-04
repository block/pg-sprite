// White-box test of what the wait outside the lock queue cannot pass: a
// chain of short readers on the table, each opened before the one before it
// commits, ends the wait as run out although no reader held the table for
// the whole of it (docs/copy-and-swap-design.md, "What the wait cannot
// pass"), while a reader that ends before the next one opens lets it pass.

package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// chainReader is one reader in the chain: its open transaction, holding
// ACCESS SHARE on the table, and its backend PID.
type chainReader struct {
	tx  pgx.Tx
	pid int32
}

// openChainReader begins a transaction on pool that reads schema.t and stays
// open until it is committed or the test ends.
func openChainReader(ctx context.Context, t *testing.T, pool *pgxpool.Pool, schema string) chainReader {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	var count int
	require.NoError(t, tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s.t", schema)).Scan(&count))
	var pid int32
	require.NoError(t, tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	return chainReader{tx: tx, pid: pid}
}

// chainLength is how many readers take turns on the table in the chain.
const chainLength = 5

// readerChainClock opens reader 0 into readers and returns the wait's clock,
// which advances only when the wait sleeps. During the wait's n-th sleep it
// opens reader n, while n is in the chain, and then commits reader n-2.
func readerChainClock(t *testing.T, f holderWaitFixture, readers *[]chainReader) holderWaitClock {
	t.Helper()
	*readers = append(*readers, openChainReader(t.Context(), t, f.admin, f.schema))
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	clock := fake.clock()
	sleep := clock.sleep
	clock.sleep = func(ctx context.Context, d time.Duration) error {
		n := len(fake.sleeps) + 1
		require.LessOrEqual(t, n, chainLength, "unexpected extra lock-holder sample")
		if n < chainLength {
			*readers = append(*readers, openChainReader(ctx, t, f.admin, f.schema))
		}
		if n >= 2 {
			require.NoError(t, (*readers)[n-2].tx.Commit(ctx), "reader %d ends only after reader %d has opened", n-2, n-1)
		}
		return sleep(ctx, d)
	}
	return clock
}

// Five readers take turns on the table under a one-second wait. Reader 0 is
// open when the wait starts. During the wait's n-th sleep, reader n opens
// and then reader n-2 commits, and the last sleep only commits reader 3, so
// every reader holds ACCESS SHARE across exactly two consecutive reads of
// pg_locks and the next reader is always open before the previous one ends:
//
//	read at  0 ms: reader 0
//	read at 200 ms: readers 0, 1   (0 seen twice)
//	read at 400 ms: readers 1, 2   (1 seen twice; 0 committed)
//	read at 600 ms: readers 2, 3   (2 seen twice; 1 committed)
//	read at 800 ms: readers 3, 4   (3 seen twice; 2 committed)
//	read at 950 ms: reader 4       (4 seen twice; 3 committed)
//
// Every two consecutive reads share a holder, so the wait never passes and runs out,
// which turns into budget-lock-exceeded for the step. That is the intended
// trade: a queued LOCK TABLE would have been granted the moment reader 0
// committed, but would have stalled every session behind it meanwhile.
//
// The holder the wait names is reader 4, the last in the chain, and its
// since is the wait elapsed when it was first seen, 800 ms, not the start of
// the wait: the reader that was there at the start committed long before the
// wait ran out. The clock advances only when the wait sleeps, so every
// elapsed value is exact.
func TestWaitOutsideLockQueueRunsOutOnAChainOfOverlappingReaders(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, `
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`)
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	var readers []chainReader
	clock := readerChainClock(t, f, &readers)

	const limit = time.Second
	var reports []*progress.LockHolderWait
	outcome, err := waitOutsideLockQueue(t.Context(), f.admin, tables, limit, clock, func(w *progress.LockHolderWait) {
		reports = append(reports, w)
	})
	require.NoError(t, err)

	require.True(t, outcome.exhausted, "a chain of overlapping readers never leaves two reads with no holder in common")
	require.Len(t, readers, chainLength, "every reader in the chain opened during the wait")
	last := readers[chainLength-1]
	assert.Equal(t, last.pid, outcome.holder.pid, "the holder named is the last reader in the chain")
	assert.Equal(t, qualifiedName(f.schema, "t"), outcome.holder.table)
	assert.Equal(t, 4*lockHolderSampleGap, outcome.holder.since,
		"since is when the wait first saw the last reader, not the start of the wait")
	assert.Equal(t, limit-lockHolderReadReserve, outcome.waited)

	table := qualifiedName(f.schema, "t")
	assert.Equal(t, []*progress.LockHolderWait{
		{PID: uint32(readers[0].pid), Table: table, Waited: lockHolderSampleGap, Limit: limit},
		{PID: uint32(readers[1].pid), Table: table, Waited: 2 * lockHolderSampleGap, Limit: limit},
		{PID: uint32(readers[2].pid), Table: table, Waited: 3 * lockHolderSampleGap, Limit: limit},
		{PID: uint32(readers[3].pid), Table: table, Waited: 4 * lockHolderSampleGap, Limit: limit},
		{PID: uint32(last.pid), Table: table, Waited: limit - lockHolderReadReserve, Limit: limit},
		nil,
	}, reports, "each read names the oldest reader still open, which moves along the chain")
}

// The same chain, seen by the step: the error names reader 4, the one
// still open when the wait ran out, and Watched is the whole 950 ms the
// table stayed held without a break, not the 150 ms reader 4 was seen
// holding it, since every read shared a holder with the read before it.
func TestAwaitLockQueueReportsTheWholeWaitOnAChainOfOverlappingReaders(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, `
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`)
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	var readers []chainReader
	clock := readerChainClock(t, f, &readers)

	const limit = time.Second
	err = awaitLockQueue(t.Context(), f.admin, tables, limit, clock, func(*progress.LockHolderWait) {})

	var lingering *LingeringHolderError
	require.ErrorAs(t, err, &lingering)
	require.Len(t, readers, chainLength, "every reader in the chain opened during the wait")
	assert.Equal(t, uint32(readers[chainLength-1].pid), lingering.PID, "the holder named is the last reader in the chain")
	assert.Equal(t, qualifiedName(f.schema, "t"), lingering.Table)
	assert.Equal(t, limit-lockHolderReadReserve, lingering.Watched, "the table was held without a break for the whole wait")
	assert.True(t, lingering.Overlapped, "the reader named was not there at the first read")
	assert.Equal(t, CodeBudgetLockExceeded, lingering.Code())
}

// The other side of the line: a reader that commits before the next one
// opens leaves two consecutive reads with no holder in common, so the wait
// passes at the second read. That is the ordinary traffic a lock budget
// absorbs, and only an overlap, as in the chain above, ends the wait.
//
//	read at  0 ms: reader 0
//	read at 200 ms: reader 1       (0 committed before 1 opened)
func TestWaitOutsideLockQueuePassesWhenTheNextReaderOpensAfterTheLastEnded(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, `
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`)
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	first := openChainReader(t.Context(), t, f.admin, f.schema)
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	clock := fake.clock()
	sleep := clock.sleep
	clock.sleep = func(ctx context.Context, d time.Duration) error {
		require.Empty(t, fake.sleeps, "the wait passes at its second read")
		require.NoError(t, first.tx.Commit(ctx), "the first reader ends before the second opens")
		openChainReader(ctx, t, f.admin, f.schema)
		return sleep(ctx, d)
	}

	outcome, err := waitOutsideLockQueue(t.Context(), f.admin, tables, time.Second, clock, func(*progress.LockHolderWait) {})
	require.NoError(t, err)
	assert.False(t, outcome.exhausted, "two reads with no holder in common pass the wait")
	assert.Equal(t, lockHolderSampleGap, outcome.waited)
}

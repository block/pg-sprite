package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// proveLeafFKRecorded reads one partition and judges it as the parent's step
// judges every partition of the tree.
func proveLeafFKRecorded(ctx context.Context, q querier, fk resolvedFK, n partitionNode, rec leafFKResult) error {
	columns, err := readFKColumnsOf(ctx, q, []partitionNode{n}, fk.spec.columns)
	if err != nil {
		return err
	}
	attnums, err := columns[n.oid].of(n, columnsForForeignKey)
	if err != nil {
		return err
	}
	fks, err := readForeignKeysOf(ctx, q, []partitionNode{n}, fk.serverMajor)
	if err != nil {
		return err
	}
	return judgeLeafFKRecorded(fk, n, attnums, fks[n.oid], rec)
}

// dailyEvents creates accounts and an events table with one partition per
// day for the given number of days, runs the leaf step on every partition,
// and returns what the parent's step proves.
func (f partitionedFKFixture) dailyEvents(t *testing.T, days int) (indexTarget, resolvedFK, map[uint32]leafFKResult) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.accounts (
		    id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events (
		    id         bigint      NOT NULL,
		    account_id bigint,
		    created_at timestamptz NOT NULL
		) PARTITION BY RANGE (created_at)`)
	for day := range days {
		f.exec(t, fmt.Sprintf(`
			CREATE TABLE %%[1]s.events_d%03d PARTITION OF %%[1]s.events
			    FOR VALUES FROM ('2026-01-01'::date + %d) TO ('2026-01-01'::date + %d)`, day, day, day+1))
	}
	fk := f.resolve(t, f.accountFK())
	target := indexTarget{tableOID: f.oid(t, "events"), schema: f.schema, table: "events"}
	tree, err := listPartitionTree(t.Context(), f.pool, target.tableOID)
	require.NoError(t, err)
	require.Len(t, tree, days)
	leaves := map[uint32]leafFKResult{}
	for _, n := range tree {
		res, err := ensureLeafForeignKey(t.Context(), f.pool, fk, n, leafFKBudget, nil)
		require.NoError(t, err)
		leaves[n.oid] = res
	}
	return target, fk, leaves
}

// parentStepStatements runs the parent's step in a transaction on a pool
// that counts statements, and returns how many the step sent between its
// first LOCK TABLE and its last read, and how long that took: the time the
// tree's SHARE ROW EXCLUSIVE is held before COMMIT.
func (f partitionedFKFixture) parentStepStatements(t *testing.T, target indexTarget, fk resolvedFK, leaves map[uint32]leafFKResult) (int64, time.Duration) {
	t.Helper()
	counter := &statementCounter{}
	cfg := f.pool.Config().Copy()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			assert.NoError(t, err)
		}
	})
	_, err = tx.Exec(t.Context(), `SET LOCAL lock_timeout = '1s'`)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), dbconn.LocalSearchPath(catalogReadPath()...))
	require.NoError(t, err)

	before := counter.n.Load()
	start := time.Now()
	out, err := adoptLeafFKs(t.Context(), tx, target, fk, leaves)
	held := time.Since(start)

	require.NoError(t, err)
	require.True(t, out.added)
	assert.Equal(t, len(leaves), out.partitions)
	statements := counter.n.Load() - before
	require.NoError(t, tx.Rollback(t.Context()))
	return statements, held
}

// The parent's step holds SHARE ROW EXCLUSIVE on the whole tree, and ACCESS
// EXCLUSIVE on the referenced table, while it proves and reads back every
// partition, so the statements it sends under those locks do not grow with
// the number of partitions: the proof and the read-back read every
// partition at once.
func TestAddPartitionedForeignKeyParentStepRoundTrips(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		statements := map[int]int64{}
		for _, days := range []int{3, 30} {
			f := newFixture(t)
			target, fk, leaves := f.dailyEvents(t, days)

			n, held := f.parentStepStatements(t, target, fk, leaves)

			statements[days] = n
			t.Logf("parent step with %d partitions: %d statements, locks held %s", days, n, held)
		}
		assert.Equal(t, statements[3], statements[30], "statements with 3 and with 30 partitions")
	})
}

// A transaction that read the referenced table and then writes the
// partitioned table deadlocks with the parent's step: the step holds the
// tree's SHARE ROW EXCLUSIVE and waits for the referenced table's ACCESS
// EXCLUSIVE behind the reader's ACCESS SHARE, and the reader's write then
// waits behind the tree's lock. The reader runs with a deadlock_timeout far
// above the server's, so the step's own deadlock check, which runs once the
// step has waited the server's deadlock_timeout, is the one that finds the
// cycle and cancels the step. The step rolls back with this build's own
// retryable code, the reader's write commits, and a rerun adopts every
// partition's foreign key.
func TestAddPartitionedForeignKeyParentStepDeadlock(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.events(t)
		reader, err := pgx.ConnectConfig(t.Context(), f.pool.Config().ConnConfig.Copy())
		require.NoError(t, err)
		t.Cleanup(func() {
			if err := reader.Close(context.WithoutCancel(t.Context())); err != nil {
				t.Logf("close the reader: %v", err)
			}
		})
		var (
			wg       sync.WaitGroup
			writeErr error
		)
		at := f.atParentStep(t, func() {
			_, err := reader.Exec(t.Context(), `BEGIN`)
			require.NoError(t, err)
			_, err = reader.Exec(t.Context(), `SET LOCAL deadlock_timeout = '1min'`)
			require.NoError(t, err)
			_, err = reader.Exec(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.accounts`, f.schema))
			require.NoError(t, err)
			readerPID := reader.PgConn().PID()
			wg.Go(func() {
				writeErr = writeOnceBlocked(t.Context(), f.pool, reader, readerPID, fmt.Sprintf(
					`INSERT INTO %s.events (id, account_id, created_at) VALUES (100000, 1, '2026-01-02')`, f.schema))
			})
		})

		_, err = f.addAt(t, addEventsAccountFK, at)
		wg.Wait()

		require.ErrorIs(t, err, ErrPartitionedForeignKeyDeadlocked)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the server's error stays in the chain: %v", err)
		assert.Equal(t, sqlstateDeadlockDetected, pgErr.Code)
		assert.Equal(t, CodePartitionedForeignKeyDeadlocked, OutcomeCode(err))
		assert.False(t, OutcomeCode(err).Permanent(), "a rerun adopts every partition")
		require.NoError(t, writeErr, "the reader's write goes ahead once the step rolls back")
		_, err = reader.Exec(t.Context(), `COMMIT`)
		require.NoError(t, err)
		assert.Empty(t, f.foreignKeys(t, "events"), "the parent has no foreign key")
		for _, leaf := range []string{"events_2026_01", "events_2026_02", "events_2026_03"} {
			fks := f.foreignKeys(t, leaf)
			require.Len(t, fks, 1, "partition %s keeps its foreign key", leaf)
			for name, k := range fks {
				assert.True(t, k.validated, "foreign key %s on %s is validated", name, leaf)
				assert.Zero(t, k.parentOID, "foreign key %s on %s is adopted by nothing", name, leaf)
			}
		}

		rep, err := f.add(t, addEventsAccountFK)

		require.NoError(t, err)
		assert.Equal(t, map[string]PartitionForeignKeyAction{
			"events_2026_01": PartitionForeignKeyFound,
			"events_2026_02": PartitionForeignKeyFound,
			"events_2026_03": PartitionForeignKeyFound,
		}, partitionFKActions(rep))
		f.requireAdopted(t, rep)
	})
}

// writeOnceBlocked waits until some session is blocked by the reader, the
// parent's step waiting for the referenced table, and then runs sql on the
// reader, which waits behind the step's lock on the tree until the deadlock
// is broken.
func writeOnceBlocked(ctx context.Context, pool *pgxpool.Pool, reader *pgx.Conn, readerPID uint32, sql string) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		blocked, err := testutil.BlockedBy(ctx, pool, readerPID)
		if err != nil {
			return fmt.Errorf("look for the step's wait: %w", err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the parent's step never waited behind the reader")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err := reader.Exec(ctx, sql)
	return err
}

package executor_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
)

// lockWaits reports whether a session waits, ungranted, for mode on the
// table with the given OID.
func (f partitionedFixture) lockWaits(t *testing.T, tableOID uint32, mode string) bool {
	t.Helper()
	var waiting bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT 1 FROM pg_locks
		                WHERE relation = $1 AND mode = $2 AND NOT granted)`, tableOID, mode).Scan(&waiting))
	return waiting
}

// runningConcurrentDrops counts the backends of the fixture's database
// still executing a DROP INDEX CONCURRENTLY.
func (f partitionedFixture) runningConcurrentDrops(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.WithoutCancel(t.Context()), `
		SELECT count(*) FROM pg_stat_activity
		 WHERE datname = current_database()
		   AND state = 'active'
		   AND query LIKE 'DROP INDEX CONCURRENTLY %'`).Scan(&n))
	return n
}

// CREATE UNIQUE INDEX pt150_b_region_uq ON pt150 (b, region) stops on
// pt150_us's duplicate rows and unwinds. Its drop of the parent's index
// waits for a session holding pt150_ap, and the caller cancels during that
// wait, which starts the cleanup's five-second cap. A second session asks
// for pt150_us behind that drop, so it is granted the moment the drop
// commits and then holds the partition: the concurrent drop of the failed
// build's invalid index waits for it, past the cap. The cap cuts that drop
// short. The build returns within the cap and one bounded step after it,
// with the drop's backend stopped, and names the invalid index under the
// name it now has, with the DROP INDEX CONCURRENTLY that removes it. Once
// the rows are corrected, running the same statement again recovers that
// index as debris and builds the index valid. The test runs on a database
// of its own, since it counts the drops running in pg_stat_activity and
// waits on its own concurrent drop, which another test's open transaction
// in the same database would hold up.
func TestBuildPartitionedIndexBoundsAnUnwindWhoseLeftoverDropIsCutShort(t *testing.T) {
	cfg := dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := partitionedFixture{pool: pool, cfg: cfg, schema: testutil.NewSchema(t, pool)}
	f.pt150(t)
	f.exec(t, `INSERT INTO %s.pt150 (id, region, b) VALUES (201, 'us', 7)`, f.schema)
	slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.cfg.URL, LockTimeout: time.Minute})
	require.NoError(t, err)
	t.Cleanup(slowLocks.Close)
	apHolder, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = apHolder.Rollback(context.WithoutCancel(t.Context())) })
	_, err = apHolder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.pt150_ap IN ACCESS SHARE MODE`, f.schema))
	require.NoError(t, err)
	usHolder, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = usHolder.Rollback(context.WithoutCancel(t.Context())) })
	apOID, usOID := f.tableOID(t, "pt150_ap"), f.tableOID(t, "pt150_us")

	var (
		queue   sync.Once
		holders sync.WaitGroup
		usErr   error
	)
	elapsed, err := stopWhen(t, f, slowLocks, "pt150", pt150UniqueIndex(f.schema), func() bool {
		if !f.lockWaits(t, apOID, "AccessExclusiveLock") {
			return false
		}
		queue.Do(func() {
			holders.Go(func() {
				_, usErr = usHolder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.pt150_us IN ACCESS SHARE MODE`, f.schema))
			})
		})
		return f.lockWaits(t, usOID, "AccessShareLock")
	}, func() {
		// The cap runs from the cancel. The parent's drop commits a
		// second later, and the concurrent drop of the leftover then
		// starts and waits for the pt150_us holder; its own five-second
		// lock wait would end only after the cap does, so the cap is
		// what cuts it short.
		time.Sleep(time.Second)
		require.NoError(t, apHolder.Rollback(context.WithoutCancel(t.Context())))
	})
	running := f.runningConcurrentDrops(t, f.pool)
	holders.Wait()
	require.NoError(t, usErr)

	t.Logf("the build returned %s after the cancel", elapsed)
	assert.Less(t, elapsed, 11*time.Second, "the cap and one bounded step after it")
	assert.Zero(t, running, "no DROP INDEX CONCURRENTLY of the build runs on after it returned")
	assert.Equal(t, executor.CodeDataFault, executor.OutcomeCode(err))
	unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
	require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
	assert.Equal(t, []string{pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize()}, unwound.Removed)
	require.Len(t, f.indexesOn(t, "pt150_us"), 1, "the cut-short drop leaves the invalid index")
	var left string
	for name, idx := range f.indexesOn(t, "pt150_us") {
		left = name
		assert.False(t, idx.valid)
	}
	leftRef := pgx.Identifier{f.schema, left}.Sanitize()
	assert.Equal(t, []string{leftRef}, unwound.Remaining, "the leftover is named as it is now in the catalog")
	assert.Contains(t, err.Error(), "DROP INDEX CONCURRENTLY "+leftRef, "the error names the statement that removes it")
	builtRef := pgx.Identifier{f.schema, f.derived(t, "pt150_b_region_uq", "pt150_us")}.Sanitize()
	assert.Contains(t, err.Error(), builtRef+" no longer exists", "the error says the name the fault printed is gone")

	require.NoError(t, usHolder.Rollback(t.Context()))
	f.exec(t, `DELETE FROM %s.pt150 WHERE id = 201`, f.schema)
	f.build(t, "pt150", pt150UniqueIndex(f.schema))
	parent, ok := f.indexesOn(t, "pt150")["pt150_b_region_uq"]
	require.True(t, ok)
	assert.True(t, parent.valid, "the rerun recovers the leftover and builds the index valid")
	for _, table := range []string{"pt150_eu", "pt150_us", "pt150_ap"} {
		assert.Len(t, f.indexesOn(t, table), 1, "%s carries only its partition index", table)
	}
}

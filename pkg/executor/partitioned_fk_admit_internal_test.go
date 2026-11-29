package executor

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// PostgreSQL 14 to 17 refuse ADD FOREIGN KEY ... NOT VALID on a partitioned
// table, so only the partitioned foreign key build adds one online there;
// from 18 the ordinary NOT VALID then VALIDATE steps do, and the build is
// not needed.
func TestPartitionedFKBuildNeededStopsAtPostgres18(t *testing.T) {
	for major, want := range map[int]bool{14: true, 15: true, 16: true, 17: true, 18: false, 19: false} {
		assert.Equal(t, want, partitionedFKBuildNeeded(major), "PostgreSQL %d", major)
	}
}

// NeedsPartitionedForeignKeyBuild answers from the server version alone:
// while another session holds the partitioned table's advisory lock, it
// still answers true before PostgreSQL 18 and false from it, and that
// session stays the lock's only holder, so the answer took no table lock.
func TestNeedsPartitionedForeignKeyBuildAnswersWithoutTheTableLock(t *testing.T) {
	cfg := dbconn.Config{URL: testutil.StartPostgres(t)}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := fkFixture{pool: pool, schema: testutil.NewSchema(t, pool)}
	f.events(t)
	major, err := dbconn.ServerMajor(t.Context(), pool)
	require.NoError(t, err)
	lock, err := dbconn.AcquireTableLock(t.Context(), cfg, f.schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

	needs, err := NeedsPartitionedForeignKeyBuild(t.Context(), pool)

	require.NoError(t, err)
	assert.Equal(t, major < 18, needs, "PostgreSQL %d", major)
	assert.Equal(t, []uint32{lock.BackendPID()}, tableLockHolders(t, pool, lock.Lock().Key()),
		"the test's session is the table lock's only holder")
}

// tableLockHolders lists the backends that hold the table lock key, read
// from pg_locks in the pool's database.
func tableLockHolders(t *testing.T, pool *pgxpool.Pool, key dbconn.TableLockKey) []uint32 {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT pid
		  FROM pg_locks
		 WHERE locktype = 'advisory'
		   AND granted
		   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		   AND classid::bigint = $1
		   AND objid::bigint = $2
		 ORDER BY pid`,
		int64(uint32(key.ClassID)), int64(uint32(key.ObjID)))
	require.NoError(t, err)
	var pids []uint32
	for rows.Next() {
		var pid uint32
		require.NoError(t, rows.Scan(&pid))
		pids = append(pids, pid)
	}
	require.NoError(t, rows.Err())
	return pids
}

package testutil

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// BlockedBy reports whether some session is waiting on a lock held by the
// session with backend process ID holder. A test that holds a lock and
// starts the code under test waits on this before acting on the wait: it
// names the holder, so another test's lock wait on a shared server, in any
// database, never satisfies it, and the holder's own granted locks do not
// either.
func BlockedBy(ctx context.Context, pool *pgxpool.Pool, holder uint32) (bool, error) {
	var blocked bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_stat_activity
			WHERE $1::pg_catalog.int4 OPERATOR(pg_catalog.=) ANY (pg_catalog.pg_blocking_pids(pid))
		)`, int64(holder)).Scan(&blocked)
	return blocked, err
}

// AdvisoryLockHolders lists, in order, the backends that hold the advisory
// lock with key (classID, objID) in the pool's database. A test pins with it
// that the code under test took no table lock: the lock's holder stays the
// test's own session alone.
func AdvisoryLockHolders(t *testing.T, pool *pgxpool.Pool, classID, objID int32) []uint32 {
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
		int64(uint32(classID)), int64(uint32(objID)))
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

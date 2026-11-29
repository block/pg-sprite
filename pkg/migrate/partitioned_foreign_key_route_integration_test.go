package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// holdEventsTableLock takes the events table's advisory lock on a session
// of the test's own and returns it; the lock is released when the test
// ends.
func holdEventsTableLock(t *testing.T, url, schema string) *dbconn.TableLockSession {
	t.Helper()
	lock, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, schema, "events")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })
	return lock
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

// On PostgreSQL 18 and later, migrate.Run adds a partitioned table's foreign
// key with the ordinary NOT VALID then VALIDATE steps, which PostgreSQL
// runs on a partitioned table there, and never reaches the partitioned
// foreign key build. The route decides from the server version alone: while
// another session holds the table's advisory lock, which the build would
// need, the run still executes, and that session stays the lock's only
// holder.
func TestRunAddsAPartitionedForeignKeyNotValidThenValidateFromPostgres18(t *testing.T) {
	pool, url, schema := partitionedEventsOnServer(t)
	major, err := dbconn.ServerMajor(t.Context(), pool)
	require.NoError(t, err)
	if major < 18 {
		t.Skipf("PostgreSQL %d refuses NOT VALID on a partitioned table, so the foreign key takes the partitioned build", major)
	}
	lock := holdEventsTableLock(t, url, schema)
	st := parseOne(t, fmt.Sprintf(`
		ALTER TABLE %[1]s.events
		    ADD CONSTRAINT events_account_fk
		    FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, fkOptions(url))

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%+v", v)
	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE %[1]s.events ADD CONSTRAINT events_account_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id) NOT VALID`, schema),
		fmt.Sprintf(`ALTER TABLE %q.%q VALIDATE CONSTRAINT %q`, schema, "events", "events_account_fk"),
	}, v.ExecutedSQL)
	assert.Equal(t, 3, foreignKeysIn(t, pool, schema), "the parent's foreign key and the one it cloned onto each partition")
	assert.Equal(t, []uint32{lock.BackendPID()}, tableLockHolders(t, pool, lock.Lock().Key()),
		"the test's session is the table lock's only holder")
}

// Before PostgreSQL 18, migrate.Run sends a partitioned table's foreign key
// to the partitioned foreign key build, and the route decides that without
// the table's advisory lock: while another session holds it, the run gets
// as far as the build, whose own attempt at the lock is what stops it, and
// nothing is added.
func TestRunRoutesAPartitionedForeignKeyToTheBuildBeforePostgres18(t *testing.T) {
	pool, url, schema := partitionedEvents(t)
	lock := holdEventsTableLock(t, url, schema)
	st := parseOne(t, fmt.Sprintf(`
		ALTER TABLE %[1]s.events
		    ADD CONSTRAINT events_account_fk
		    FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, fkOptions(url))

	heldErr, held := errors.AsType[*dbconn.TableLockHeldError](err)
	require.True(t, held, "the build's own lock attempt stops the run: %v", err)
	assert.Equal(t, lock.BackendPID(), heldErr.Holder.PID)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Zero(t, foreignKeysIn(t, pool, schema), "nothing was added")
	assert.Equal(t, []uint32{lock.BackendPID()}, tableLockHolders(t, pool, lock.Lock().Key()),
		"the test's session is the table lock's only holder")
}

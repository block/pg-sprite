package dbconn_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// applicationKey is an application's own schema lock, a bigint it holds with
// pg_advisory_lock(bigint) to change its schema and with
// pg_advisory_lock_shared(bigint) for work a schema change must not meet.
const applicationKey int64 = 0x62757a7a64656c31

// runLockLossDeadline bounds how long a lost run lock may take to be
// reported: two keepalive intervals, with margin.
const runLockLossDeadline = 10 * time.Second

// connectAs opens a plain session to url under applicationName, standing in
// for the application that shares the run lock's key.
func connectAs(t *testing.T, url, applicationName string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	require.NoError(t, err)
	cfg.RuntimeParams["application_name"] = applicationName
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	return conn
}

// The run lock is the application's own key: an exclusive holder and shared
// holders of the single-bigint form both keep pg-sprite from taking it, and
// the refusal names each holder, while the two-argument form of the same 64
// bits, a separate key space in PostgreSQL, does not conflict at all.
func TestRunLockConflictsOnlyWithTheSingleBigintKey(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	cfg := dbconn.Config{URL: url}

	exclusive := connectAs(t, url, "relay-migrator")
	_, err := exclusive.Exec(t.Context(), "SELECT pg_advisory_lock($1::bigint)", applicationKey)
	require.NoError(t, err)
	const wait = 300 * time.Millisecond
	_, err = dbconn.AcquireRunLock(t.Context(), cfg, applicationKey, dbconn.RunLockOptions{Wait: wait})
	heldErr, ok := errors.AsType[*dbconn.RunLockHeldError](err)
	require.True(t, ok, "an exclusive holder refuses the run lock with the typed error, got %v", err)
	assert.Equal(t, applicationKey, heldErr.Key)
	assert.GreaterOrEqual(t, heldErr.Waited, wait, "the whole wait is spent retrying before the refusal")
	assert.Equal(t, []dbconn.RunLockHolder{{
		PID: exclusive.PgConn().PID(), ApplicationName: "relay-migrator", Mode: dbconn.RunLockModeExclusive,
	}}, withoutStarts(t, heldErr.Holders))
	_, err = exclusive.Exec(t.Context(), "SELECT pg_advisory_unlock($1::bigint)", applicationKey)
	require.NoError(t, err)

	first := connectAs(t, url, "relay-deletion-a")
	second := connectAs(t, url, "relay-deletion-b")
	for _, conn := range []*pgx.Conn{first, second} {
		_, err := conn.Exec(t.Context(), "SELECT pg_advisory_lock_shared($1::bigint)", applicationKey)
		require.NoError(t, err)
	}
	_, err = dbconn.AcquireRunLock(t.Context(), cfg, applicationKey, dbconn.RunLockOptions{})
	heldErr, ok = errors.AsType[*dbconn.RunLockHeldError](err)
	require.True(t, ok, "shared holders refuse the run lock too, got %v", err)
	want := []dbconn.RunLockHolder{
		{PID: first.PgConn().PID(), ApplicationName: "relay-deletion-a", Mode: dbconn.RunLockModeShared},
		{PID: second.PgConn().PID(), ApplicationName: "relay-deletion-b", Mode: dbconn.RunLockModeShared},
	}
	assert.ElementsMatch(t, want, withoutStarts(t, heldErr.Holders))
	for _, conn := range []*pgx.Conn{first, second} {
		_, err := conn.Exec(t.Context(), "SELECT pg_advisory_unlock_shared($1::bigint)", applicationKey)
		require.NoError(t, err)
	}

	// The same 64 bits as two int4 halves: a different lock to PostgreSQL.
	pair := connectAs(t, url, "pair-form")
	key := applicationKey
	_, err = pair.Exec(t.Context(), "SELECT pg_advisory_lock($1::int4, $2::int4)",
		int32(key>>32), int32(uint32(key)))
	require.NoError(t, err)
	session, err := dbconn.AcquireRunLock(t.Context(), cfg, applicationKey, dbconn.RunLockOptions{})
	require.NoError(t, err, "the two-argument form of the same bits must not hold the run lock")

	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, session.Confirm(t.Context(), pool), "the pool sees the key granted to the run lock session")
	require.NoError(t, session.Release(t.Context()))
	var free bool
	require.NoError(t, exclusive.QueryRow(t.Context(), "SELECT pg_try_advisory_lock($1::bigint)", applicationKey).Scan(&free))
	assert.True(t, free, "a released run lock is free for the application again")
}

// A key whose holder lets go inside the wait is taken: the run lock retries
// rather than refusing on the first attempt.
func TestRunLockWaitsForAHolderThatLetsGo(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	holder := connectAs(t, url, "relay-deletion")
	_, err := holder.Exec(t.Context(), "SELECT pg_advisory_lock_shared($1::bigint)", applicationKey)
	require.NoError(t, err)
	released := make(chan error, 1)
	timer := time.AfterFunc(500*time.Millisecond, func() {
		_, err := holder.Exec(context.WithoutCancel(t.Context()), "SELECT pg_advisory_unlock_shared($1::bigint)", applicationKey)
		released <- err
	})
	t.Cleanup(func() { timer.Stop() })

	session, err := dbconn.AcquireRunLock(t.Context(), dbconn.Config{URL: url}, applicationKey, dbconn.RunLockOptions{Wait: time.Minute})
	require.NoError(t, err)
	require.NoError(t, <-released)
	require.NoError(t, session.Release(t.Context()))
}

// A run lock session that dies is reported lost, and the confirmation a
// run makes before its next step fails as a lost run lock, which is an
// invariant violation (LK-6).
func TestRunLockLossIsReported(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	cfg := dbconn.Config{URL: url}
	session, err := dbconn.AcquireRunLock(t.Context(), cfg, applicationKey, dbconn.RunLockOptions{Keepalive: 100 * time.Millisecond})
	require.NoError(t, err)
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	var terminated bool
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT pg_terminate_backend($1)", session.BackendPID()).Scan(&terminated))
	require.True(t, terminated)
	select {
	case <-session.Done():
		require.ErrorIs(t, session.Err(), dbconn.ErrRunLockLost, "a loss the keepalive records is a lost run lock")
		require.ErrorIs(t, session.Err(), dbconn.ErrInvariantViolation)
	case <-time.After(runLockLossDeadline):
		t.Fatalf("run lock loss was not detected within %s", runLockLossDeadline)
	}
	err = session.Confirm(t.Context(), pool)
	require.ErrorIs(t, err, dbconn.ErrRunLockLost)
	require.ErrorIs(t, err, dbconn.ErrInvariantViolation)
	assert.Error(t, session.Release(t.Context()), "a lost session cannot release the key it lost")
}

// withoutStarts returns holders with BackendStart cleared, after checking
// that each holder's start was read: every holder in these tests runs as the
// role reading pg_stat_activity, which sees its own sessions' starts.
func withoutStarts(t *testing.T, holders []dbconn.RunLockHolder) []dbconn.RunLockHolder {
	t.Helper()
	out := make([]dbconn.RunLockHolder, 0, len(holders))
	for _, h := range holders {
		assert.False(t, h.BackendStart.IsZero(), "backend %d's start is read", h.PID)
		h.BackendStart = time.Time{}
		out = append(out, h)
	}
	return out
}

// A key with its top bit set, in either 32-bit half, is split into the
// unsigned halves pg_locks reports, so a holder of it is named in the
// refusal and the run lock session's own grant confirms from a pool. The
// CLI takes such keys as negative decimals, such as -1.
func TestRunLockKeysWithHighBitsRoundTrip(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	cfg := dbconn.Config{URL: url}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	for _, key := range []int64{-1, math.MinInt64, 0x80000000, 0x7fffffff80000000} {
		holder := connectAs(t, url, "app")
		_, err := holder.Exec(t.Context(), "SELECT pg_advisory_lock($1::bigint)", key)
		require.NoError(t, err)
		_, err = dbconn.AcquireRunLock(t.Context(), cfg, key, dbconn.RunLockOptions{})
		heldErr, ok := errors.AsType[*dbconn.RunLockHeldError](err)
		require.True(t, ok, "key %d: %v", key, err)
		require.Len(t, heldErr.Holders, 1, "key %d", key)
		assert.Equal(t, holder.PgConn().PID(), heldErr.Holders[0].PID, "key %d", key)
		_, err = holder.Exec(t.Context(), "SELECT pg_advisory_unlock($1::bigint)", key)
		require.NoError(t, err)

		session, err := dbconn.AcquireRunLock(t.Context(), cfg, key, dbconn.RunLockOptions{})
		require.NoError(t, err, "key %d", key)
		require.NoError(t, session.Confirm(t.Context(), pool), "key %d", key)
		require.NoError(t, session.Release(t.Context()))
	}
}

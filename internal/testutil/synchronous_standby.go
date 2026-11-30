package testutil

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SetSynchronousStandbyNames sets synchronous_standby_names server-wide on
// the server pool connects to and waits until a session of pool sees it, so
// every later commit waits for the standbys names lists. The server must be
// the test's own, from StartPostgresWithSettings or StartPrimaryWithStandby,
// since the setting reaches every database on it. Create the test's
// relations first: a commit made while no listed standby is connected
// waits until one is. The cleanup resets the setting before the cleanups
// registered earlier run, so dropping the test's schema never waits for a
// standby the server does not have.
func SetSynchronousStandbyNames(t *testing.T, pool *pgxpool.Pool, names string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), fmt.Sprintf("ALTER SYSTEM SET synchronous_standby_names = '%s'", names))
	require.NoError(t, err, "set synchronous_standby_names")
	t.Cleanup(func() {
		// t.Context is cancelled by cleanup time; strip the cancellation.
		ctx := context.WithoutCancel(t.Context())
		_, err := pool.Exec(ctx, "ALTER SYSTEM RESET synchronous_standby_names")
		assert.NoError(t, err, "reset synchronous_standby_names")
		_, err = pool.Exec(ctx, "SELECT pg_catalog.pg_reload_conf()")
		assert.NoError(t, err, "reload after resetting synchronous_standby_names")
	})
	_, err = pool.Exec(t.Context(), "SELECT pg_catalog.pg_reload_conf()")
	require.NoError(t, err, "reload after setting synchronous_standby_names")
	require.Eventually(t, func() bool {
		var got string
		err := pool.QueryRow(t.Context(), "SHOW synchronous_standby_names").Scan(&got)
		return err == nil && got == names
	}, 10*time.Second, 50*time.Millisecond, "synchronous_standby_names takes effect")
}

// AwaitSynchronousStandbys waits until n WAL senders on the server pool
// connects to report sync_state sync.
func AwaitSynchronousStandbys(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var synchronous int
		err := pool.QueryRow(t.Context(),
			"SELECT count(*) FROM pg_catalog.pg_stat_replication WHERE sync_state = 'sync'").Scan(&synchronous)
		return err == nil && synchronous == n
	}, 10*time.Second, 50*time.Millisecond, "%d standbys become synchronous", n)
}

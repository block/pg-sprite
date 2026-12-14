package dbconn_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// TestRequirePQTLSAgainstPostgreSQL runs the requirement against a real
// server that accepts only TLS. A server without a post-quantum group in its
// key exchange groups, which is every server before PostgreSQL 18 and 18 with
// its default ssl_groups, refuses the post-quantum-only offer with a TLS
// alert, so the pool is never opened. On PostgreSQL 18, once ssl_groups
// names X25519MLKEM768, the same configuration connects over TLS.
func TestRequirePQTLSAgainstPostgreSQL(t *testing.T) {
	pg := testutil.StartPostgresTLS(t)
	classical := dbconn.Config{URL: pg.URL, CACertPath: pg.CACertPath}
	required := classical
	required.RequirePQTLS = true

	admin, err := dbconn.NewPool(t.Context(), classical)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	var major int
	require.NoError(t, admin.QueryRow(t.Context(),
		"SELECT current_setting('server_version_num')::int / 10000").Scan(&major))

	t.Run("a server that does not offer the group refuses the handshake", func(t *testing.T) {
		if major >= 18 {
			var groups string
			require.NoError(t, admin.QueryRow(t.Context(), "SHOW ssl_groups").Scan(&groups))
			require.NotContains(t, strings.ToUpper(groups), "MLKEM", "the default ssl_groups must leave the group out for this case")
		}
		_, err := dbconn.NewPool(t.Context(), required)
		var alert *net.OpError
		require.ErrorAs(t, err, &alert)
		assert.Equal(t, "remote error", alert.Op, "the server refuses the post-quantum-only offer")
	})

	if major < 18 {
		return
	}
	t.Run("PostgreSQL 18 with the group in ssl_groups negotiates it", func(t *testing.T) {
		_, err := admin.Exec(t.Context(), "ALTER SYSTEM SET ssl_groups = 'X25519MLKEM768:X25519:prime256v1'")
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_, err := admin.Exec(ctx, "ALTER SYSTEM RESET ssl_groups")
			assert.NoError(t, err)
			_, err = admin.Exec(ctx, "SELECT pg_reload_conf()")
			assert.NoError(t, err)
		})
		_, err = admin.Exec(t.Context(), "SELECT pg_reload_conf()")
		require.NoError(t, err)

		// The postmaster applies the reload asynchronously, so a connection
		// opened just after it can still meet the old groups.
		var pool *pgxpool.Pool
		reloadDeadline := time.Now().Add(10 * time.Second)
		for pool == nil {
			pool, err = dbconn.NewPool(t.Context(), required)
			if err != nil {
				require.True(t, time.Now().Before(reloadDeadline), "the server never negotiated the group: %v", err)
				time.Sleep(100 * time.Millisecond)
			}
		}
		t.Cleanup(pool.Close)
		var sslInUse bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&sslInUse))
		assert.True(t, sslInUse)
	})
}

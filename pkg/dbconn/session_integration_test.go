package dbconn_test

import (
	"context"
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

// A pool session is opened as the pool opens its own: with the pool's
// startup parameters, after its BeforeConnect hook, and through its
// AfterConnect hook. Every notice the server sends it reaches the pool's
// notice handler and the caller's both.
func TestConnectPoolSessionPreparesTheSessionAsThePoolDoes(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(testutil.StartPostgres(t))
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "4000"
	// A config that names no connect timeout gets the pool's own two
	// minutes, so a dial to an unreachable server ends.
	cfg.ConnConfig.ConnectTimeout = 0
	var poolNotices, sessionNotices []string
	cfg.ConnConfig.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { poolNotices = append(poolNotices, n.Message) }
	cfg.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error {
		cc.RuntimeParams["application_name"] = "set before connect"
		return nil
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET statement_timeout = 7000")
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conn, err := dbconn.ConnectPoolSession(t.Context(), pool, func(_ *pgconn.PgConn, n *pgconn.Notice) {
		sessionNotices = append(sessionNotices, n.Message)
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	assert.Equal(t, 2*time.Minute, conn.Config().ConnectTimeout)

	for setting, want := range map[string]string{
		"lock_timeout":      "4s",
		"application_name":  "set before connect",
		"statement_timeout": "7s",
	} {
		var shown string
		require.NoError(t, conn.QueryRow(t.Context(), "SHOW "+setting).Scan(&shown), setting)
		assert.Equal(t, want, shown, setting)
	}

	_, err = conn.Exec(t.Context(), `DO $$ BEGIN RAISE NOTICE 'from the pool session'; END $$`)
	require.NoError(t, err)
	assert.Equal(t, []string{"from the pool session"}, sessionNotices)
	assert.Equal(t, []string{"from the pool session"}, poolNotices)
}

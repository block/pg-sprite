//go:build integration

package dbconn_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// Config.Database opens every connection in the named database instead of
// the one the URL names, keeping the rest of the URL; left empty, the URL's
// database is used.
func TestPoolOpensTheDatabaseConfigNames(t *testing.T) {
	url := testutil.StartPostgres(t)
	other := testutil.NewDatabase(t, url)
	otherPool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: other})
	require.NoError(t, err)
	var otherName string
	require.NoError(t, otherPool.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&otherName))
	otherPool.Close()

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	var defaultName string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&defaultName))
	pool.Close()
	require.NotEqual(t, otherName, defaultName)

	pool, err = dbconn.NewPool(t.Context(), dbconn.Config{URL: url, Database: otherName})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var name string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&name))
	assert.Equal(t, otherName, name)
}

package preflight_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// goneFixture connects to a fresh server and makes a schema to drop
// relations from.
func goneFixture(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, testutil.NewSchema(t, pool)
}

// A name no relation bears is proven gone, and the proof carries the
// connected database and the names it was asked about.
func TestCheckTableGoneProvesAFreeName(t *testing.T) {
	pool, schema := goneFixture(t)
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_catalog.current_database()`).Scan(&database))

	gone, err := preflight.CheckTableGone(t.Context(), pool, schema, "orders", false)
	require.NoError(t, err)
	assert.Equal(t, database, gone.Database())
	assert.Equal(t, schema, gone.Schema())
	assert.Equal(t, "orders", gone.Table())
	assert.False(t, gone.LogicalDecoding())
}

// A table in a schema that no longer exists is gone too, so a missing
// schema is no refusal.
func TestCheckTableGoneProvesANameInAMissingSchema(t *testing.T) {
	pool, _ := goneFixture(t)

	gone, err := preflight.CheckTableGone(t.Context(), pool, "no_such_schema", "orders", false)
	require.NoError(t, err)
	assert.Equal(t, "no_such_schema", gone.Schema())
}

// A dropped table has no search_path resolution, so both names are
// required; an empty one is an error, not a name that is free.
func TestCheckTableGoneNeedsBothNames(t *testing.T) {
	pool, schema := goneFixture(t)

	_, err := preflight.CheckTableGone(t.Context(), pool, "", "orders", false)
	require.Error(t, err)
	assert.NotErrorIs(t, err, preflight.ErrRelationExists)
	_, err = preflight.CheckTableGone(t.Context(), pool, schema, "", false)
	require.Error(t, err)
	assert.NotErrorIs(t, err, preflight.ErrRelationExists)
}

// Any relation under the name, whatever its kind, means the table is not
// gone: a table is discarded under its shape proof, and anything else
// under the name is refused.
func TestCheckTableGoneRefusesEveryRelationKindUnderTheName(t *testing.T) {
	pool, schema := goneFixture(t)
	for _, ddl := range []string{
		`
			CREATE TABLE %s.a_table (
				id bigint PRIMARY KEY
			)`,
		`
			CREATE VIEW %s.a_view AS
			SELECT 1 AS id`,
		`
			CREATE SEQUENCE %s.a_sequence`,
		`
			CREATE INDEX a_table_id_idx ON %s.a_table (id)`,
	} {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
		require.NoError(t, err)
	}

	for _, name := range []string{"a_table", "a_view", "a_sequence", "a_table_id_idx"} {
		_, err := preflight.CheckTableGone(t.Context(), pool, schema, name, false)
		assert.ErrorIs(t, err, preflight.ErrRelationExists, name)
	}
}

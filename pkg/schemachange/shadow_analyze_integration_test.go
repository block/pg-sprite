package schemachange

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// A run that only finishes an earlier swap made no ANALYZE, so it reads
// the swapped-in table's row count instead. A table never analyzed
// (reltuples -1) is reported as not analyzed, so the verdict names the
// ANALYZE to run; once analyzed it is reported as nothing, since the run
// cannot say who analyzed it; and a relation the catalog no longer holds
// is reported as not analyzed, with the failed read as its cause.
func TestFinishedSwapStatisticsReadsTheSwappedInTable(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	orders := pgx.Identifier{schema, "orders"}.Sanitize()
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE `+orders+` (
			id bigint PRIMARY KEY,
			amount bigint NOT NULL
		) WITH (autovacuum_enabled = false)`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO `+orders+` SELECT g, g FROM generate_series(1, 100) g`)
	require.NoError(t, err)
	var relation uint32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, orders).Scan(&relation))

	never := finishedSwapStatistics(t.Context(), pool, relation)
	require.NotNil(t, never, "a table never analyzed is reported")
	assert.False(t, never.Analyzed)
	require.Error(t, never.Err)

	_, err = pool.Exec(t.Context(), `ANALYZE `+orders)
	require.NoError(t, err)
	assert.Nil(t, finishedSwapStatistics(t.Context(), pool, relation), "an analyzed table is not reported")

	_, err = pool.Exec(t.Context(), `DROP TABLE `+orders)
	require.NoError(t, err)
	gone := finishedSwapStatistics(t.Context(), pool, relation)
	require.NotNil(t, gone, "a failed read is reported")
	assert.False(t, gone.Analyzed)
	require.ErrorIs(t, gone.Err, pgx.ErrNoRows)
}

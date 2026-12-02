package loadproof_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// With rows 1 to 10 and a save through key 6, the harness's outage writes
// land on the two highest keys at or below the save: key 6 is updated and
// key 5 is deleted, and the keys on either side are left alone. Both
// writes are rows the resumed copy will not copy again, so only the kept
// slot can carry them into the new table.
func TestWriteAtOrBelowUpdatesTheHighestKeyAndDeletesTheNext(t *testing.T) {
	dsn := testutil.StartPostgres(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	table := testutil.NewWorkloadTable(t, pool)
	require.NoError(t, table.SeedRows(t.Context(), 10))

	written, err := writeAtOrBelow(t.Context(), pool, table, 6)
	require.NoError(t, err)
	assert.Equal(t, []int64{6, 5}, written)

	var label string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT label
		FROM `+table.Qualified()+`
		WHERE id = 6`).Scan(&label))
	assert.Equal(t, "row-6o", label, "key 6 is updated")
	var present []int64
	rows, err := pool.Query(t.Context(), `
		SELECT id
		FROM `+table.Qualified()+`
		WHERE id IN (4, 5, 7, 10)
		ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		present = append(present, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{4, 7, 10}, present, "key 5 is deleted; keys 4, 7 and 10 are untouched")
}

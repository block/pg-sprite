package preflight_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
)

// sourceFixture makes the orders table in a fresh schema and returns the
// pool, the schema, and the table's OID, the one a run's row records as
// its source.
func sourceFixture(t *testing.T) (*pgxpool.Pool, string, uint32) {
	t.Helper()
	pool, schema := goneFixture(t)
	orders := pgx.Identifier{schema, "orders"}.Sanitize()
	_, err := pool.Exec(t.Context(), `
		CREATE TABLE `+orders+` (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	var oid uint32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, orders).Scan(&oid))
	return pool, schema, oid
}

// The source dropped and a table made again under its name: no relation
// bears the recorded OID, so the source is proven dropped, and the proof
// carries the connected database and the names the run's slot and
// publication derive from.
//
//	DROP TABLE orders;
//	CREATE TABLE orders (id bigint PRIMARY KEY);
func TestCheckSourceDroppedProvesASourceDroppedAndMadeAgain(t *testing.T) {
	pool, schema, oid := sourceFixture(t)
	orders := pgx.Identifier{schema, "orders"}.Sanitize()
	_, err := pool.Exec(t.Context(), `DROP TABLE `+orders)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE `+orders+` (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_catalog.current_database()`).Scan(&database))

	dropped, err := preflight.CheckSourceDropped(t.Context(), pool, schema, "orders", oid)
	require.NoError(t, err)
	assert.Equal(t, database, dropped.Database())
	assert.Equal(t, schema, dropped.Schema())
	assert.Equal(t, "orders", dropped.Table())
	assert.Equal(t, oid, dropped.SourceOID())
	assert.Equal(t, preflight.CopySwapDecodingName(database, schema, "orders"), dropped.DecodingName())
}

// The source renamed and a table made under its old name: the recorded
// OID still names a relation, so the source is not dropped, whatever now
// stands under the name.
//
//	ALTER TABLE orders RENAME TO orders_renamed;
//	CREATE TABLE orders (id bigint PRIMARY KEY);
func TestCheckSourceDroppedRefusesARenamedSource(t *testing.T) {
	pool, schema, oid := sourceFixture(t)
	orders := pgx.Identifier{schema, "orders"}.Sanitize()
	_, err := pool.Exec(t.Context(), `ALTER TABLE `+orders+` RENAME TO orders_renamed`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE `+orders+` (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)

	_, err = preflight.CheckSourceDropped(t.Context(), pool, schema, "orders", oid)
	assert.ErrorIs(t, err, preflight.ErrSourceStands)
}

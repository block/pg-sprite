package preflight_test

import (
	"context"

	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// A publication sends a column a table gains when it publishes any change
// of the table without a column list, whether it names the table, a
// partitioned parent above it, its schema, or every table, and whether it
// publishes inserts, only deletes, or only truncates; one with a column
// list, or one that publishes nothing, does not, and an unlogged table is
// never published. A publication that sends stored generated columns is
// named for them too. Each is named only while a pgoutput slot that is not
// the engine's own may be reading it.
func TestReadTablePublishing(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	databaseURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.listed (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.deletes (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.truncates (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.unpublished (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.events (id bigint, kind text) PARTITION BY LIST (kind);
		CREATE TABLE public.events_a PARTITION OF public.events FOR VALUES IN ('a');
		CREATE TABLE public.quiet (id bigint PRIMARY KEY);
		CREATE PUBLICATION pub_orders FOR TABLE public.orders, public.events;
		CREATE PUBLICATION pub_deletes FOR TABLE public.deletes WITH (publish = 'delete');
		CREATE PUBLICATION pub_truncates FOR TABLE public.truncates WITH (publish = 'truncate');
		CREATE PUBLICATION pub_nothing FOR TABLE public.unpublished WITH (publish = '')`)
	require.NoError(t, err)
	version := serverVersionNum(t, pool)
	if version >= 150000 {
		_, err = pool.Exec(t.Context(), `
			CREATE PUBLICATION pub_listed FOR TABLE public.listed (id);
			CREATE SCHEMA staging;
			CREATE TABLE staging.kept (id bigint PRIMARY KEY);
			CREATE UNLOGGED TABLE staging.scratch (id bigint PRIMARY KEY);
			CREATE PUBLICATION pub_staging FOR TABLES IN SCHEMA staging`)
		require.NoError(t, err)
	}
	if version >= 180000 {
		_, err = pool.Exec(t.Context(), `
			CREATE TABLE public.generated (id bigint PRIMARY KEY);
			CREATE PUBLICATION pub_generated FOR TABLE public.generated, public.orders WITH (publish_generated_columns = stored)`)
		require.NoError(t, err)
	}

	readIn := func(schema, table string) preflight.Publishing {
		t.Helper()
		got, err := preflight.ReadTablePublishing(t.Context(), pool, schema, table)
		require.NoError(t, err, table)
		return got
	}
	read := func(table string) preflight.Publishing { return readIn("public", table) }

	// No slot reads any publication yet, and the engine's own slot is
	// not a reader.
	createSlot(t, pool, "pgsprite_0123abcd")
	assert.Equal(t, preflight.Publishing{}, read("orders"), "no slot but the engine's")

	createSlot(t, pool, "sub_read_table")
	slot := []string{`"sub_read_table"`}
	orders := preflight.Publishing{Publications: []string{`"pub_orders"`}, Slots: slot}
	if version >= 180000 {
		orders = preflight.Publishing{
			Publications:          []string{`"pub_generated"`, `"pub_orders"`},
			Slots:                 slot,
			GeneratedPublications: []string{`"pub_generated"`},
		}
		assert.Equal(t, preflight.Publishing{
			Publications:          []string{`"pub_generated"`},
			Slots:                 slot,
			GeneratedPublications: []string{`"pub_generated"`},
		}, read("generated"), "generated")
	}
	for table, want := range map[string]preflight.Publishing{
		"orders":      orders,
		"events":      {Publications: []string{`"pub_orders"`}, Slots: slot},
		"events_a":    {Publications: []string{`"pub_orders"`}, Slots: slot},
		"deletes":     {Publications: []string{`"pub_deletes"`}, Slots: slot},
		"truncates":   {Publications: []string{`"pub_truncates"`}, Slots: slot},
		"listed":      {},
		"unpublished": {},
		"quiet":       {},
		"missing":     {},
	} {
		assert.Equal(t, want, read(table), table)
	}
	if version >= 150000 {
		assert.Equal(t, preflight.Publishing{Publications: []string{`"pub_staging"`}, Slots: slot}, readIn("staging", "kept"), "staging.kept")
		assert.Equal(t, preflight.Publishing{}, readIn("staging", "scratch"), "staging.scratch")
	}
}

// A new permanent table is published by every publication FOR ALL TABLES
// or FOR TABLES IN SCHEMA that covers its schema and publishes any change,
// one that publishes only truncates included.
func TestReadNewTablePublishing(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	databaseURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE SCHEMA other;
		CREATE PUBLICATION pub_all FOR ALL TABLES;
		CREATE PUBLICATION pub_all_truncates FOR ALL TABLES WITH (publish = 'truncate');
		CREATE PUBLICATION pub_all_nothing FOR ALL TABLES WITH (publish = '')`)
	require.NoError(t, err)
	inSchema := serverVersionNum(t, pool) >= 150000
	if inSchema {
		_, err = pool.Exec(t.Context(), `CREATE PUBLICATION pub_public FOR TABLES IN SCHEMA public`)
		require.NoError(t, err)
	}
	createSlot(t, pool, "sub_read_new_table")

	slot := []string{`"sub_read_new_table"`}
	everyTable := []string{`"pub_all"`, `"pub_all_truncates"`}
	publicTable := preflight.Publishing{Publications: everyTable, Slots: slot}
	if inSchema {
		publicTable.Publications = []string{`"pub_all"`, `"pub_all_truncates"`, `"pub_public"`}
	}
	for schema, want := range map[string]preflight.Publishing{
		"public": publicTable,
		"other":  {Publications: everyTable, Slots: slot},
	} {
		got, err := preflight.ReadNewTablePublishing(t.Context(), pool, schema)
		require.NoError(t, err)
		assert.Equal(t, want, got, schema)
	}
}

// createSlot creates a pgoutput logical replication slot that nothing
// reads, and drops it when the test ends. Slot names are server-wide, and
// packages can share one server, so each test names its own.
func createSlot(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err, "create slot %s", name)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, name)
		assert.NoError(t, err, "drop slot %s", name)
	})
}

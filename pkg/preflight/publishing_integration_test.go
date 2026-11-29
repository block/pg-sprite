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

// A publication sends a column a table gains when it publishes the table's
// inserts or updates without a column list, whether it names the table, a
// partitioned parent above it, or every table; one with a column list, or
// one that publishes only deletes, does not. Each is named only while a
// pgoutput slot that is not the engine's own may be reading it.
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
		CREATE TABLE public.events (id bigint, kind text) PARTITION BY LIST (kind);
		CREATE TABLE public.events_a PARTITION OF public.events FOR VALUES IN ('a');
		CREATE TABLE public.quiet (id bigint PRIMARY KEY);
		CREATE PUBLICATION pub_orders FOR TABLE public.orders, public.events;
		CREATE PUBLICATION pub_deletes FOR TABLE public.deletes WITH (publish = 'delete')`)
	require.NoError(t, err)
	if serverVersionNum(t, pool) >= 150000 {
		_, err = pool.Exec(t.Context(), `CREATE PUBLICATION pub_listed FOR TABLE public.listed (id)`)
		require.NoError(t, err)
	}

	read := func(table string) preflight.Publishing {
		t.Helper()
		got, err := preflight.ReadTablePublishing(t.Context(), pool, "public", table)
		require.NoError(t, err, table)
		return got
	}

	// No slot reads any publication yet, and the engine's own slot is
	// not a reader.
	createSlot(t, pool, "pgsprite_0123abcd")
	assert.Equal(t, preflight.Publishing{}, read("orders"), "no slot but the engine's")

	createSlot(t, pool, "sub_read_table")
	slot := []string{`"sub_read_table"`}
	for table, want := range map[string]preflight.Publishing{
		"orders":   {Publications: []string{`"pub_orders"`}, Slots: slot},
		"events":   {Publications: []string{`"pub_orders"`}, Slots: slot},
		"events_a": {Publications: []string{`"pub_orders"`}, Slots: slot},
		"listed":   {},
		"deletes":  {},
		"quiet":    {},
		"missing":  {},
	} {
		assert.Equal(t, want, read(table), table)
	}
}

// A new permanent table is published by every publication FOR ALL TABLES
// or FOR TABLES IN SCHEMA that covers its schema, unless the table is a
// partition and the publication publishes partitions through their root.
func TestReadNewTablePublishing(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	databaseURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE SCHEMA other;
		CREATE PUBLICATION pub_all FOR ALL TABLES WITH (publish_via_partition_root = true)`)
	require.NoError(t, err)
	inSchema := serverVersionNum(t, pool) >= 150000
	if inSchema {
		_, err = pool.Exec(t.Context(), `CREATE PUBLICATION pub_public FOR TABLES IN SCHEMA public`)
		require.NoError(t, err)
	}
	createSlot(t, pool, "sub_read_new_table")

	slot := []string{`"sub_read_new_table"`}
	publicTable := preflight.Publishing{Publications: []string{`"pub_all"`}, Slots: slot}
	publicPartition := preflight.Publishing{}
	if inSchema {
		publicTable.Publications = append(publicTable.Publications, `"pub_public"`)
		publicPartition = preflight.Publishing{Publications: []string{`"pub_public"`}, Slots: slot}
	}
	for _, tc := range []struct {
		schema    string
		partition bool
		want      preflight.Publishing
	}{
		{"public", false, publicTable},
		{"public", true, publicPartition},
		{"other", false, preflight.Publishing{Publications: []string{`"pub_all"`}, Slots: slot}},
		{"other", true, preflight.Publishing{}},
	} {
		got, err := preflight.ReadNewTablePublishing(t.Context(), pool, tc.schema, tc.partition)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, "%s, partition %v", tc.schema, tc.partition)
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

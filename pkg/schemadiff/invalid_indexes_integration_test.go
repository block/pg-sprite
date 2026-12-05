package schemadiff_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A schema holding an unfinished unique build on a plain table, an unfinished
// build on a partition, and a partitioned parent's index that one partition
// has no index attached to lists all three, each with what an operator needs
// to fix it: whether a rebuild meets duplicates, whether the table is a
// partition, and which partitions a parent index is missing on. A build that
// failed on duplicate rows leaves an index no write maintains. Valid indexes
// are not listed.
func TestListInvalidIndexes(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL);
INSERT INTO %[1]s.events VALUES (1, 'dup'), (2, 'dup');
CREATE TABLE %[1]s.metrics (id bigint NOT NULL, at date NOT NULL, host text) PARTITION BY RANGE (at);
CREATE TABLE %[1]s.metrics_2026 PARTITION OF %[1]s.metrics FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE TABLE %[1]s.metrics_2027 PARTITION OF %[1]s.metrics FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
INSERT INTO %[1]s.metrics_2026 VALUES (1, '2026-03-01', 'a'), (2, '2026-03-01', 'a');
CREATE INDEX metrics_host_idx ON ONLY %[1]s.metrics (host);
CREATE INDEX metrics_2026_host_idx ON %[1]s.metrics_2026 (host);
ALTER INDEX %[1]s.metrics_host_idx ATTACH PARTITION %[1]s.metrics_2026_host_idx;`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY events_name_key ON %s.events (name)", schema))
	require.Error(t, err, "a unique build over duplicates leaves an invalid entry")
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY metrics_2026_host_key ON %s.metrics_2026 (host)", schema))
	require.Error(t, err, "a unique build over duplicates leaves an invalid entry on the partition")

	got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Zero(t, got[1].Bytes, "a partitioned parent's index has no storage of its own")
	for i := range got {
		got[i].Bytes = 0 // a failed build's size depends on how far it wrote
	}
	assert.Equal(t, []schemadiff.InvalidIndex{
		{Table: "events", Name: "events_name_key", Unique: true, BuilderObservable: true},
		{Table: "metrics", Name: "metrics_host_idx", Partitioned: true, Unattached: []string{"metrics_2027"}, Ready: true, BuilderObservable: true},
		{Table: "metrics_2026", Name: "metrics_2026_host_key", Unique: true, Partition: true, BuilderObservable: true},
	}, got)
}

// An invalid index a backend is still building names that backend, so a
// caller can say to wait for the build rather than drop the index under it.
// A role without pg_read_all_stats sees the build's progress row with its
// target withheld, so for that role no builder is visible and the silence is
// reported as unobservable rather than as no build.
func TestListInvalidIndexesNamesABuildStillRunning(t *testing.T) {
	url := testutil.StartPostgres(t)
	superuser, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(superuser.Close)
	schema := testutil.NewSchema(t, superuser)

	role := "limited_" + schema
	_, err = superuser.Exec(t.Context(), fmt.Sprintf(`
		CREATE ROLE %[1]s LOGIN PASSWORD 'limited';
		GRANT USAGE ON SCHEMA %[2]s TO %[1]s;
		CREATE TABLE %[2]s.t (id int PRIMARY KEY, c int);
		INSERT INTO %[2]s.t VALUES (1, 7), (2, 8)`, role, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := superuser.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("DROP OWNED BY %[1]s; DROP ROLE %[1]s", role))
		if err != nil {
			t.Logf("drop role %s: %v", role, err)
		}
	})
	limited, err := dbconn.NewPool(t.Context(), dbconn.Config{
		URL: url,
		BeforeConnect: func(_ context.Context, cc *pgx.ConnConfig) error {
			cc.User = role
			cc.Password = "limited"
			return nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(limited.Close)

	// A repeatable-read snapshot holds the build in its wait for older
	// snapshots, after its catalog entry exists and before it is valid.
	blocker, err := superuser.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var n int
	require.NoError(t, blocker.QueryRow(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.t", schema)).Scan(&n))
	buildCtx, cancelBuild := context.WithCancel(t.Context())
	done := make(chan error, 1)
	t.Cleanup(func() {
		cancelBuild()
		select {
		case err := <-done:
			t.Logf("the cancelled build returned: %v", err)
		case <-time.After(30 * time.Second):
			t.Error("the cancelled build did not return")
		}
		require.NoError(t, blocker.Rollback(context.WithoutCancel(t.Context())))
	})
	go func() {
		_, err := superuser.Exec(buildCtx, fmt.Sprintf("CREATE INDEX CONCURRENTLY t_c_idx ON %s.t (c)", schema))
		done <- err
	}()

	var running schemadiff.InvalidIndex
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, err := schemadiff.ListInvalidIndexes(t.Context(), superuser, schema)
		if !assert.NoError(c, err) {
			return
		}
		if assert.Len(c, got, 1) && assert.NotZero(c, got[0].BuilderPID) {
			running = got[0]
		}
	}, 30*time.Second, 50*time.Millisecond, "the blocked build must show as building its index")
	assert.Equal(t, "t_c_idx", running.Name)
	assert.True(t, running.BuilderObservable)

	hidden, err := schemadiff.ListInvalidIndexes(t.Context(), limited, schema)
	require.NoError(t, err)
	require.Len(t, hidden, 1)
	assert.Equal(t, "t_c_idx", hidden[0].Name)
	assert.Zero(t, hidden[0].BuilderPID, "the view withholds another role's build from this role")
	assert.False(t, hidden[0].BuilderObservable, "a withheld build is unobservable, not absent")
}

// An invalid index that writes still maintain reports its size on disk, so a
// caller can say what it costs every write. A concurrent build cancelled
// while it waits for older snapshots leaves one: its rows are built and
// writes update it, but it never became valid. The size is the index's own,
// not its table's.
func TestListInvalidIndexesReportsTheIndexSize(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.pads (id bigint PRIMARY KEY, pad text NOT NULL);
INSERT INTO %[1]s.pads SELECT g, pg_catalog.repeat('x', 200) FROM pg_catalog.generate_series(1, 2000) g;`, schema))
	require.NoError(t, err)

	// A repeatable-read snapshot holds the build in its wait for older
	// snapshots, after it built the index's rows and made it ready.
	blocker, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback(context.WithoutCancel(t.Context())) })
	var n int
	require.NoError(t, blocker.QueryRow(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.pads", schema)).Scan(&n))
	done := make(chan error, 1)
	go func() {
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE INDEX CONCURRENTLY pads_pad_idx ON %s.pads (pad)", schema))
		done <- err
	}()
	var builder uint32
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
		if !assert.NoError(c, err) {
			return
		}
		if assert.Len(c, got, 1) && assert.True(c, got[0].Ready) && assert.NotZero(c, got[0].BuilderPID) {
			builder = got[0].BuilderPID
		}
	}, 30*time.Second, 50*time.Millisecond, "the held build must reach a ready index")
	var cancelled bool
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT pg_catalog.pg_cancel_backend($1)", int32(builder)).Scan(&cancelled))
	require.True(t, cancelled)
	select {
	case err := <-done:
		require.Error(t, err, "the cancelled build must not finish")
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled build did not return")
	}
	require.NoError(t, blocker.Rollback(t.Context()))

	var indexBytes, tableBytes int64
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(
		"SELECT pg_catalog.pg_relation_size('%[1]s.pads_pad_idx'::regclass), pg_catalog.pg_relation_size('%[1]s.pads'::regclass)", schema)).
		Scan(&indexBytes, &tableBytes))
	require.NotEqual(t, tableBytes, indexBytes)

	got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "pads_pad_idx", got[0].Name)
	assert.True(t, got[0].Ready, "writes still maintain it")
	assert.Equal(t, indexBytes, got[0].Bytes)
	assert.Greater(t, got[0].Bytes, int64(8192), "the index holds every row")
}

// An operator drops an invalid index while a listing runs. The listing has
// already read the index from the catalog, and its size read waits on the
// drop's lock. Once the drop commits the index is gone, so the listing leaves
// it out and still lists the rest, rather than failing as a whole.
func TestListInvalidIndexesLeavesOutAnIndexDroppedWhileItWaits(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, LockTimeout: 30 * time.Second})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL, kind text NOT NULL);
INSERT INTO %[1]s.events VALUES (1, 'dup', 'a'), (2, 'dup', 'a');`, schema))
	require.NoError(t, err)
	for _, ddl := range []string{
		"CREATE UNIQUE INDEX CONCURRENTLY events_name_key ON %s.events (name)",
		"CREATE UNIQUE INDEX CONCURRENTLY events_kind_key ON %s.events (kind)",
	} {
		_, err = pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
		require.Error(t, err, "a unique build over duplicates leaves an invalid entry")
	}

	dropper, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = dropper.Rollback(context.WithoutCancel(t.Context())) })
	_, err = dropper.Exec(t.Context(), fmt.Sprintf("DROP INDEX %s.events_kind_key", schema))
	require.NoError(t, err)

	type listing struct {
		got []schemadiff.InvalidIndex
		err error
	}
	done := make(chan listing, 1)
	go func() {
		got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
		done <- listing{got, err}
	}()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting bool
		err := pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_locks l
			               JOIN pg_catalog.pg_class c ON c.oid = l.relation
			               WHERE NOT l.granted AND c.relname = 'events_kind_key')`).Scan(&waiting)
		if assert.NoError(c, err) {
			assert.True(c, waiting)
		}
	}, 30*time.Second, 20*time.Millisecond, "the listing must wait on the drop's lock")
	require.NoError(t, dropper.Commit(t.Context()))

	select {
	case result := <-done:
		require.NoError(t, result.err)
		require.Len(t, result.got, 1)
		assert.Equal(t, "events_name_key", result.got[0].Name)
	case <-time.After(30 * time.Second):
		t.Fatal("the listing did not return after the drop committed")
	}
}

// A REINDEX CONCURRENTLY that fails part-way leaves its copy of the index
// invalid beside the index it rebuilt, and the listing names that index, so a
// caller can say the copy is only a duplicate to drop. Each reindex here
// fails for real, on an expression index whose function now raises, so the
// server names each copy itself: with a number when the first copy's name is
// taken, and with the index's name truncated to fit the suffix, on a
// multibyte boundary when one falls there. An exact name wins over a
// truncated one. A copy left by a reindex that did not finish, under
// _ccold, is matched the same way. An invalid index under a copy's name
// whose definition matches no valid index, such as a failed unique build
// beside a non-unique index, names none, and neither does one with no valid
// index of that name on its table.
func TestListInvalidIndexesNamesTheIndexAReindexCopyBelongsTo(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	const long = "orders_customer_region_created_at_status_and_priority_lookup_ix"
	require.Len(t, long, 63)
	wide := "idx_" + strings.Repeat("é", 29)
	require.Len(t, wide, 62)
	// x is 54 bytes, so its copy's name reaches the length at which the
	// server may have truncated it, and x_more starts with x.
	x := strings.Repeat("x", 54)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE FUNCTION %[1]s.f(v text) RETURNS text IMMUTABLE LANGUAGE plpgsql AS $$BEGIN RETURN v; END$$;
CREATE TABLE %[1]s.pads (id bigint PRIMARY KEY, pad text NOT NULL);
CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, region text NOT NULL);
CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, kind text NOT NULL);
CREATE TABLE %[1]s.labels (id bigint PRIMARY KEY, name text NOT NULL);
CREATE TABLE %[1]s.notes (id bigint PRIMARY KEY, body text NOT NULL);
CREATE TABLE %[1]s.tags (id bigint PRIMARY KEY, name text NOT NULL);
INSERT INTO %[1]s.pads VALUES (1, 'dup'), (2, 'dup');
INSERT INTO %[1]s.orders VALUES (1, 'eu');
INSERT INTO %[1]s.events VALUES (1, 'click');
INSERT INTO %[1]s.labels VALUES (1, 'red');
INSERT INTO %[1]s.notes VALUES (1, 'hi');
INSERT INTO %[1]s.tags VALUES (1, 'dup'), (2, 'dup');
CREATE INDEX pads_pad_idx ON %[1]s.pads (pad);
CREATE INDEX %[2]s ON %[1]s.orders (%[1]s.f(region));
CREATE INDEX events_kind_idx ON %[1]s.events (%[1]s.f(kind));
CREATE INDEX "%[3]s" ON %[1]s.labels (%[1]s.f(name));
CREATE INDEX %[4]s ON %[1]s.notes (%[1]s.f(body));
CREATE INDEX %[4]s_more ON %[1]s.notes (%[1]s.f(body));
CREATE OR REPLACE FUNCTION %[1]s.f(v text) RETURNS text IMMUTABLE LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'f fails'; END$$;`,
		schema, long, wide, x))
	require.NoError(t, err)
	for _, failing := range []string{
		fmt.Sprintf("REINDEX INDEX CONCURRENTLY %s.%s", schema, long),
		fmt.Sprintf("REINDEX INDEX CONCURRENTLY %s.%s", schema, long),
		fmt.Sprintf(`REINDEX INDEX CONCURRENTLY %s."%s"`, schema, wide),
		fmt.Sprintf("REINDEX INDEX CONCURRENTLY %s.%s", schema, x),
		fmt.Sprintf("CREATE INDEX CONCURRENTLY events_kind_idx_ccold ON %[1]s.events (%[1]s.f(kind))", schema),
		fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY pads_pad_idx_ccnew ON %s.pads (pad)", schema),
		fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY tags_name_ccnew ON %s.tags (name)", schema),
	} {
		_, err = pool.Exec(t.Context(), failing)
		require.Error(t, err, "%s must fail and leave an invalid index behind", failing)
	}

	got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
	require.NoError(t, err)
	reindexOf := map[string]string{}
	for _, ix := range got {
		reindexOf[ix.Table+"."+ix.Name] = ix.ReindexOf
	}
	// The server truncates the index's name to 63 bytes less the suffix, and
	// a multibyte name one byte further, to the last whole character.
	assert.Equal(t, map[string]string{
		"orders." + long[:57] + "_ccnew":  long,
		"orders." + long[:56] + "_ccnew1": long,
		"labels." + wide[:56] + "_ccnew":  wide,
		"notes." + x + "_ccnew":           x,
		"events.events_kind_idx_ccold":    "events_kind_idx",
		"pads.pads_pad_idx_ccnew":         "",
		"tags.tags_name_ccnew":            "",
	}, reindexOf)
}

package planner_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A type change PostgreSQL relabels in place still rebuilds, on a
// partitioned parent, the index of every partition attached to a
// partitioned index that reads the column, under the change's ACCESS
// EXCLUSIVE on the whole tree; on a plain table it keeps the index. So the
// planner may route the change native only when no partitioned index reads
// the column. Each case widens orders.note from varchar(10) to varchar(20)
// on a parent with two partitions, classifies it from facts introspected
// off the live tree, runs it, and reads the filenode of every table and
// index in the tree before and after: a changed index filenode is a rebuild.
// The expected rebuild is stated per case, and the server must agree.
func TestRelabelOnAPartitionedParentMatchesTheServer(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// Each case's index statement names its schema as %[1]s.
	cases := []struct {
		name     string
		index    string
		route    planner.Route
		rebuilds bool
		// subPartitioned makes orders_2026 a partitioned table with one
		// partition of its own.
		subPartitioned bool
	}{
		{
			name:  "no index reads the column",
			index: "",
			route: planner.RouteNative,
		},
		{
			name:     "a partitioned index on the column",
			index:    "CREATE INDEX orders_note_idx ON %[1]s.orders (note)",
			route:    planner.RouteCopyAndSwap,
			rebuilds: true,
		},
		{
			name:     "a partitioned expression index",
			index:    "CREATE INDEX orders_note_lower_idx ON %[1]s.orders (lower(note))",
			route:    planner.RouteCopyAndSwap,
			rebuilds: true,
		},
		{
			name:     "a partitioned index whose predicate reads the column",
			index:    "CREATE INDEX orders_noted_idx ON %[1]s.orders (id) WHERE note IS NOT NULL",
			route:    planner.RouteCopyAndSwap,
			rebuilds: true,
		},
		{
			name:     "a unique constraint over the column and the partition key",
			index:    "ALTER TABLE %[1]s.orders ADD CONSTRAINT orders_note_day_key UNIQUE (note, day)",
			route:    planner.RouteCopyAndSwap,
			rebuilds: true,
		},
		{
			// An index one partition has of its own is not attached to a
			// partitioned index, and the server keeps it.
			name:  "only a partition's own index",
			index: "CREATE INDEX orders_2026_note_idx ON %[1]s.orders_2026 (note)",
			route: planner.RouteNative,
		},
		{
			// A partitioned partition's own partitioned index is attached to
			// nothing on orders, yet the change reaches it through the tree.
			name:           "a sub-partition's own partitioned index",
			index:          "CREATE INDEX orders_2026_note_idx ON %[1]s.orders_2026 (note)",
			route:          planner.RouteCopyAndSwap,
			rebuilds:       true,
			subPartitioned: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := testutil.NewSchema(t, pool)
			sub := ""
			if tc.subPartitioned {
				sub = fmt.Sprintf(` PARTITION BY RANGE (id);
				CREATE TABLE %[1]s.orders_2026_all PARTITION OF %[1]s.orders_2026
				    FOR VALUES FROM (MINVALUE) TO (MAXVALUE)`, pgx.Identifier{schema}.Sanitize())
			}
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders (
				    id   bigint NOT NULL,
				    day  date NOT NULL,
				    note varchar(10)
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
				    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')%[2]s;
				CREATE TABLE %[1]s.orders_2027 PARTITION OF %[1]s.orders
				    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
				INSERT INTO %[1]s.orders
				SELECT g, DATE '2026-01-01' + (g %% 700), 'n' || g FROM generate_series(1, 500) g`,
				pgx.Identifier{schema}.Sanitize(), sub))
			require.NoError(t, err)
			if tc.index != "" {
				_, err = pool.Exec(t.Context(), fmt.Sprintf(tc.index, pgx.Identifier{schema}.Sanitize()))
				require.NoError(t, err)
			}

			live, err := schemadiff.Introspect(t.Context(), pool, schema, "orders")
			require.NoError(t, err)
			facts := planner.FactsFrom(live)
			facts.PartitionedIndexColumns, err = preflight.PartitionedIndexColumns(t.Context(), pool, schema, "orders")
			require.NoError(t, err)
			alter := fmt.Sprintf("ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)", pgx.Identifier{schema}.Sanitize())
			plan, err := planner.Classify(alter, facts)
			require.NoError(t, err)
			require.Len(t, plan.Decisions, 1)
			decision := plan.Decisions[0]

			before := treeFilenodes(t, pool, schema)
			_, err = pool.Exec(t.Context(), alter)
			require.NoError(t, err)
			after := treeFilenodes(t, pool, schema)

			require.Equal(t, len(before), len(after))
			rebuilt := false
			for name, rel := range before {
				if after[name] == rel {
					continue
				}
				require.Equal(t, "i", rel.kind, "the change rewrote the table %s, which a relabel never does", name)
				rebuilt = true
			}
			assert.Equal(t, tc.rebuilds, rebuilt, "server rebuild of an index for %s", tc.name)
			assert.Equal(t, tc.route, decision.Route, "route (reason %s)", decision.Reason)
			assert.False(t, decision.Unverified)
			if decision.Route == planner.RouteNative {
				assert.Equal(t, planner.ReasonBinaryCoercible, decision.Reason)
				assert.False(t, rebuilt, "a native verdict must never rebuild an index of the tree")
			} else {
				assert.Equal(t, planner.ReasonTypeRewrite, decision.Reason)
			}
		})
	}

	t.Run("a parent whose partitioned indexes were not read fails closed", func(t *testing.T) {
		facts := planner.Facts{
			ColumnTypes: map[string]string{"note": "character varying(10)"},
			Storage:     planner.StoragePartitionedParent,
		}
		plan, err := planner.Classify("ALTER TABLE orders ALTER COLUMN note TYPE varchar(20)", facts)
		require.NoError(t, err)
		require.Len(t, plan.Decisions, 1)
		assert.Equal(t, planner.RouteCopyAndSwap, plan.Decisions[0].Route)
		assert.True(t, plan.Decisions[0].Unverified)
	})
}

// relation is one relation's kind and filenode.
type relation struct {
	kind     string
	filenode int64
}

// treeFilenodes reads the kind and filenode of every relation in schema
// that has storage: the partitions and their indexes.
func treeFilenodes(t *testing.T, pool *pgxpool.Pool, schema string) map[string]relation {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT relname, relkind::text, relfilenode::int8
		  FROM pg_class
		 WHERE relnamespace = $1::regnamespace
		   AND relkind IN ('r', 'i')`, schema)
	require.NoError(t, err)
	defer rows.Close()
	rels := map[string]relation{}
	for rows.Next() {
		var name string
		var r relation
		require.NoError(t, rows.Scan(&name, &r.kind, &r.filenode))
		rels[name] = r
	}
	require.NoError(t, rows.Err())
	return rels
}

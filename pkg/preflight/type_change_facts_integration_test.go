package preflight_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
)

// partitionedIndexes reads the partitioned indexes of the fixture's
// orders, failing the test on an error.
func (f rewriteFixture) partitionedIndexes(t *testing.T) map[string][]preflight.PartitionedIndex {
	t.Helper()
	indexes, err := preflight.PartitionedIndexes(t.Context(), f.pool, f.schema, "orders")
	require.NoError(t, err)
	return indexes
}

// plainIndex is the PartitionedIndex for the plain index name in the
// fixture's schema.
func (f rewriteFixture) plainIndex(name string) preflight.PartitionedIndex {
	return preflight.PartitionedIndex{Name: pgx.Identifier{f.schema, name}.Sanitize(), Kind: preflight.PartitionedIndexPlain}
}

// An index on the parent of a sub-partitioned tree is named once, under the
// parent: the sub-partitioned partition's index attached to it goes with
// it on a DROP INDEX, so it is not named on its own. An index created on
// the sub-partitioned partition alone is attached to nothing above it, so
// it is named too, since a type change on the parent rebuilds its
// partitions' indexes as well.
func TestPartitionedIndexesNamesEachTopIndexOfASubPartitionedTree(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.orders (
		    id     bigint NOT NULL,
		    day    date NOT NULL,
		    region text NOT NULL,
		    note   varchar(10)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')
		    PARTITION BY LIST (region);
		CREATE TABLE %[1]s.orders_2026_eu PARTITION OF %[1]s.orders_2026
		    FOR VALUES IN ('eu');
		CREATE INDEX orders_note_idx ON %[1]s.orders (note);
		CREATE INDEX orders_2026_region_note_idx ON %[1]s.orders_2026 (region, note)`)

	indexes := f.partitionedIndexes(t)
	assert.Equal(t, []preflight.PartitionedIndex{
		f.plainIndex("orders_2026_region_note_idx"),
		f.plainIndex("orders_note_idx"),
	}, indexes["note"], "orders_2026_note_idx, attached to orders_note_idx, is not named")
	assert.Equal(t, []preflight.PartitionedIndex{
		f.plainIndex("orders_2026_region_note_idx"),
	}, indexes["region"])
	assert.NotContains(t, indexes, "day", "no partitioned index reads day")
}

// A partitioned index reads a column as one of several keys, in an
// expression, in its predicate, or as an INCLUDE column, and is named under
// each column it reads. A column no index reads has no entry.
func TestPartitionedIndexesNamesAnIndexUnderEachColumnItReads(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.orders (
		    id    bigint NOT NULL,
		    day   date NOT NULL,
		    label varchar(10),
		    note  varchar(10),
		    code  varchar(10),
		    memo  varchar(10)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE INDEX orders_note_day_idx ON %[1]s.orders (note, day);
		CREATE INDEX orders_lower_code_idx ON %[1]s.orders (lower(code));
		CREATE INDEX orders_id_memo_set_idx ON %[1]s.orders (id) WHERE memo <> '';
		CREATE INDEX orders_id_inc_label_idx ON %[1]s.orders (id) INCLUDE (label)`)

	indexes := f.partitionedIndexes(t)
	assert.Equal(t, map[string][]preflight.PartitionedIndex{
		"note":  {f.plainIndex("orders_note_day_idx")},
		"day":   {f.plainIndex("orders_note_day_idx")},
		"code":  {f.plainIndex("orders_lower_code_idx")},
		"memo":  {f.plainIndex("orders_id_memo_set_idx")},
		"label": {f.plainIndex("orders_id_inc_label_idx")},
		"id":    {f.plainIndex("orders_id_inc_label_idx"), f.plainIndex("orders_id_memo_set_idx")},
	}, indexes)
}

// Three partitioned indexes read note: a plain one, a standalone unique
// one, and the one a unique constraint is backed by. Each is named in name
// order with its kind, the constraint's name quoted, and only the plain one
// is droppable. An index whose name needs quoting comes back quoted, as
// DROP INDEX takes it.
func TestPartitionedIndexesNamesEachKindOfIndex(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.orders (
		    id   bigint NOT NULL,
		    day  date NOT NULL,
		    note varchar(10),
		    CONSTRAINT "Orders Note Day" UNIQUE (note, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE INDEX "Orders Note" ON %[1]s.orders (note);
		CREATE UNIQUE INDEX orders_note_id_day_key ON %[1]s.orders (note, id, day)`)

	got := f.partitionedIndexes(t)["note"]
	require.Equal(t, []preflight.PartitionedIndex{
		f.plainIndex("Orders Note"),
		{Name: pgx.Identifier{f.schema, "Orders Note Day"}.Sanitize(), Kind: preflight.PartitionedIndexConstraint, Constraint: `"Orders Note Day"`},
		{Name: pgx.Identifier{f.schema, "orders_note_id_day_key"}.Sanitize(), Kind: preflight.PartitionedIndexUnique},
	}, got)
	assert.Equal(t, []bool{true, false, false}, []bool{got[0].Droppable(), got[1].Droppable(), got[2].Droppable()})
	_, err := f.pool.Exec(t.Context(), `DROP INDEX `+got[0].Name)
	require.NoError(t, err, "the quoted name is one DROP INDEX takes")
}

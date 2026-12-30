package migrate_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// retypeOrders creates orders partitioned by day, with two partitions,
// a label column no index reads and a note column the partitioned index
// orders_note_idx reads, and returns the pool and the schema.
func retypeOrders(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, schema := retypePool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id    bigint NOT NULL,
		    day   date NOT NULL,
		    label varchar(10),
		    note  varchar(10),
		    CONSTRAINT orders_pkey PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.orders_2027 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
		CREATE INDEX orders_note_idx ON %[1]s.orders (note);
		INSERT INTO %[1]s.orders
		SELECT g, DATE '2026-01-01' + (g %% 700), 'l' || g, 'n' || g FROM generate_series(1, 500) g`, schema))
	require.NoError(t, err)
	return pool, schema
}

// retypePool returns a pool on a fresh database and a fresh schema in it,
// for a test that creates its own partitioned tree.
func retypePool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	// The pool holds every session copy-and-swap needs, so a run with the
	// route opened reaches its preflight on a runner with few CPUs, where
	// the default pool is smaller.
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{})})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, testutil.NewSchema(t, pool)
}

// columnTypeOf reads the declared type of column on schema.table.
func columnTypeOf(t *testing.T, pool *pgxpool.Pool, schema, table, column string) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		 WHERE attrelid = format('%I.%I', $1::text, $2::text)::regclass AND attname = $3`,
		schema, table, column).Scan(&typ))
	return typ
}

// indexFilenode reads the filenode of schema.index.
func indexFilenode(t *testing.T, pool *pgxpool.Pool, schema, index string) int64 {
	t.Helper()
	var node int64
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_relation_filenode(format('%I.%I', $1::text, $2::text)::regclass)::int8`, schema, index).Scan(&node))
	return node
}

// Widening a column of a partitioned parent that no partitioned index reads
// is a relabel on every partition, so Run executes it natively and each
// partition carries the new type.
func TestRunRelabelsAParentColumnNoPartitionedIndexReads(t *testing.T) {
	pool, schema := retypeOrders(t)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN label TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	for _, table := range []string{"orders", "orders_2026", "orders_2027"} {
		assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, table, "label"), table)
	}
}

// Widening a column a partitioned index reads would rebuild every
// partition's index under ACCESS EXCLUSIVE on the whole tree, so it is not a
// relabel: the planner routes it to copy-and-swap, which the run does not
// open, and Run refuses it with nothing executed. Opening the route would
// not run it, since copy-and-swap does not take a partitioned parent, so
// the refusal's cause is partitioned-index-rebuild, not the closed route's
// copy-and-swap-not-enabled. The verdict names orders_note_idx as the one
// partitioned index that reads the column, a plain one, so dropping it
// first is the way to run the change without the tree-wide lock; the
// primary key over (id, day) does not read note and is not named. The
// partitions' indexes keep their filenodes and the column keeps its type.
func TestRunRefusesAParentRetypeThatWouldRebuildEveryPartitionIndex(t *testing.T) {
	pool, schema := retypeOrders(t)
	before := indexFilenode(t, pool, schema, "orders_2026_note_idx")
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, v.Cause, "the partitioned index, not the closed route, is what stops the change")
	require.Equal(t, []preflight.PartitionedIndex{
		{Name: pgx.Identifier{schema, "orders_note_idx"}.Sanitize(), Kind: preflight.PartitionedIndexPlain},
	}, v.PartitionedIndexes)
	assert.True(t, v.PartitionedIndexes[0].Droppable(), "a plain index leaves the drop path open")
	assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2026_note_idx"), "no partition index was rebuilt")
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2026", "note"))
}

// A standalone unique index over the retyped column and the partition key
// is a partitioned index too, so widening the column would rebuild every
// partition's unique index under the tree-wide lock, and Run refuses it as
// partitioned-index-rebuild. Dropping the index for a while is no way
// forward here: while it is gone duplicates can be written, and its
// rebuild then fails on them. So the verdict names the index with kind
// unique, which is not droppable, and the run leaves only the locked
// --force run. The JSON carries the index under partitioned_indexes.
func TestRunNamesAUniquePartitionedIndexARetypeWouldRebuildWithNoDropPath(t *testing.T) {
	pool, schema := retypePool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.accounts (
		    id    bigint NOT NULL,
		    day   date NOT NULL,
		    email varchar(10) NOT NULL
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.accounts_2026 PARTITION OF %[1]s.accounts
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE UNIQUE INDEX accounts_email_key ON %[1]s.accounts (email, day)`, schema))
	require.NoError(t, err)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.accounts ALTER COLUMN email TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, v.Cause)
	name := pgx.Identifier{schema, "accounts_email_key"}.Sanitize()
	require.Equal(t, []preflight.PartitionedIndex{
		{Name: name, Kind: preflight.PartitionedIndexUnique},
	}, v.PartitionedIndexes)
	assert.False(t, v.PartitionedIndexes[0].Droppable(), "a unique index offers no drop path")

	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, []any{map[string]any{"name": name, "kind": "unique"}}, got["partitioned_indexes"])
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "accounts_2026", "email"))
}

// A partitioned primary key over the retyped column is backed by a
// partitioned index, which PostgreSQL drops only with the constraint, so
// there is no drop path either: the verdict names the key's index with
// kind constraint and the constraint it backs, and it is not droppable.
func TestRunNamesAPrimaryKeyPartitionedIndexARetypeWouldRebuildWithNoDropPath(t *testing.T) {
	pool, schema := retypePool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.codes (
		    code varchar(10) NOT NULL,
		    day  date NOT NULL,
		    CONSTRAINT codes_pkey PRIMARY KEY (code, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.codes_2026 PARTITION OF %[1]s.codes
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`, schema))
	require.NoError(t, err)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.codes ALTER COLUMN code TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, v.Cause)
	require.Equal(t, []preflight.PartitionedIndex{{
		Name:       pgx.Identifier{schema, "codes_pkey"}.Sanitize(),
		Kind:       preflight.PartitionedIndexConstraint,
		Constraint: `"codes_pkey"`,
	}}, v.PartitionedIndexes)
	assert.False(t, v.PartitionedIndexes[0].Droppable(), "a constraint's index offers no drop path")
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "codes_2026", "code"))
}

// With the route opened, the same widening reaches copy-and-swap's
// preflight, which takes the partitioned parent as a tree's root but
// copies it chunked by one integer key, so it refuses orders' (id, day)
// key before it builds anything: the refusal the narrowed cause above
// tells the operator not to walk into. Nothing is rebuilt.
func TestRunRefusesAParentRetypeThatWouldRebuildEveryPartitionIndexWithCopySwapOpened(t *testing.T) {
	pool, schema := retypeOrders(t)
	before := indexFilenode(t, pool, schema, "orders_2026_note_idx")
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, copySwapRunOptions(pool.Config().ConnString(), schema+".orders"))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCausePKUnsupported), v.Cause)
	assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2026_note_idx"), "no partition index was rebuilt")
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2026", "note"))
}

// A retype that rewrites the column on any table routes to copy-and-swap
// whether or not an index reads it, and dropping an index would not run it,
// so the closed route keeps its own cause: integer to bigint on a plain
// table's indexed column, and bigint to numeric on the partitioned parent's
// id, which its partitioned primary key reads.
func TestRunKeepsTheClosedRouteCauseForARetypeThatRewrites(t *testing.T) {
	t.Run("plain table", func(t *testing.T) {
		url := testutil.NewDatabase(t, testutil.StartPostgres(t))
		pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		schema := testutil.NewSchema(t, pool)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.items (
			    id  bigint PRIMARY KEY,
			    qty integer NOT NULL
			);
			CREATE INDEX items_qty_idx ON %[1]s.items (qty)`, schema))
		require.NoError(t, err)
		st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.items ALTER COLUMN qty TYPE bigint`, schema))

		v, err := migrate.Run(t.Context(), pool, st, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, v.Cause)
		assert.Equal(t, "integer", columnTypeOf(t, pool, schema, "items", "qty"))
	})

	t.Run("partitioned parent", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN id TYPE numeric`, schema))

		v, err := migrate.Run(t.Context(), pool, st, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, v.Cause)
		assert.Equal(t, "bigint", columnTypeOf(t, pool, schema, "orders_2026", "id"))
	})
}

// The desired-state door reads the same fact: a desired file that widens the
// unindexed column converges natively, and one that widens the indexed
// column is refused with nothing executed.
func TestRunDesiredRetypesAParentColumnByItsPartitionedIndexes(t *testing.T) {
	desired := func(label, note string) string {
		return fmt.Sprintf(`CREATE TABLE "orders" (
    "id" bigint NOT NULL,
    "day" date NOT NULL,
    "label" %s,
    "note" %s,
    CONSTRAINT "orders_pkey" PRIMARY KEY (id, day)
) PARTITION BY RANGE (day);

CREATE INDEX orders_note_idx ON orders USING btree (note);`, label, note)
	}

	t.Run("an unindexed column relabels", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, desired("character varying(20)", "character varying(10)")),
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, "orders_2027", "label"))
	})

	t.Run("an indexed column is refused", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		before := indexFilenode(t, pool, schema, "orders_2027_note_idx")
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, desired("character varying(10)", "character varying(20)")),
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.CausePartitionedIndexRebuild, res.Cause)
		assert.Equal(t, []preflight.PartitionedIndex{
			{Name: pgx.Identifier{schema, "orders_note_idx"}.Sanitize(), Kind: preflight.PartitionedIndexPlain},
		}, res.PartitionedIndexes, "the desired-state door names the index the imperative one does")
		assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2027_note_idx"), "no partition index was rebuilt")
		assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2027", "note"))
	})

	// The planner reads the partitioned index off the live table, so a file
	// that removes it in the same plan does not make the retype a relabel:
	// the plan still routes the retype to copy-and-swap, and the drop needs a
	// run of its own before the column is retyped.
	t.Run("removing the index in the same file still routes the retype to copy-and-swap", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		before := indexFilenode(t, pool, schema, "orders_2027_note_idx")
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema: schema,
			Desired: parseDesired(t, `CREATE TABLE "orders" (
    "id" bigint NOT NULL,
    "day" date NOT NULL,
    "label" character varying(10),
    "note" character varying(20),
    CONSTRAINT "orders_pkey" PRIMARY KEY (id, day)
) PARTITION BY RANGE (day);`),
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		var retype *plan.Statement
		for i := range res.Plan.Statements {
			if res.Plan.Statements[i].Kind == schemadiff.ChangeAlterType {
				retype = &res.Plan.Statements[i]
			}
		}
		require.NotNil(t, retype, "the plan retypes note")
		require.Len(t, retype.Decisions, 1)
		assert.Equal(t, planner.RouteCopyAndSwap, retype.Decisions[0].Route, "the retype is classified against the live index")
		assert.False(t, retype.Decisions[0].Unverified)
		assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2027_note_idx"), "the index was neither dropped nor rebuilt")
		assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2027", "note"))
	})
}

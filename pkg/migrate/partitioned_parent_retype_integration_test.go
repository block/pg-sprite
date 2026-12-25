package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	"github.com/block/pg-sprite/pkg/router"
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

// retypeRunOptions are runOptions with the connection the online partitioned
// retype opens its table lock session from.
func retypeRunOptions(pool *pgxpool.Pool) migrate.Options {
	opts := runOptions()
	opts.Connection = dbconn.Config{URL: pool.Config().ConnString()}
	return opts
}

// Widening a column a partitioned index reads would rebuild every
// partition's index under ACCESS EXCLUSIVE on the whole tree if run as
// written. The planner routes it to copy-and-swap, which does not take a
// partitioned parent, and Run runs it as the online partitioned retype
// instead: each partition gets a copy of its index built concurrently, and
// one brief transaction retypes the column and attaches the copies under
// the partitioned index. Every partition carries the new type, the
// partitioned index is valid, and each partition's index keeps its name,
// so no copy is left under its own name.
func TestRunRetypesAParentColumnAPartitionedIndexReadsOnline(t *testing.T) {
	pool, schema := retypeOrders(t)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, retypeRunOptions(pool))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	for _, table := range []string{"orders", "orders_2026", "orders_2027"} {
		assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, table, "note"), table)
	}
	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT indisvalid FROM pg_index WHERE indexrelid = format('%I.orders_note_idx', $1::text)::regclass`,
		schema).Scan(&valid))
	assert.True(t, valid, "the partitioned index is valid")
	assert.Nil(t, v.RetypeIndexCopies, "every copy was attached, so none is named as left")
	assert.Equal(t, []string{"orders_2026_note_idx", "orders_2026_pkey", "orders_2027_note_idx", "orders_2027_pkey"},
		partitionIndexNames(t, pool, schema), "each partition index keeps its name")
	// The retype deleted the column's statistics, and autovacuum never
	// analyzes a partitioned parent, so the run analyzes it itself.
	require.NotNil(t, v.StatisticsRefresh)
	assert.Equal(t, verdict.StatisticsRefresh{Columns: []string{"note"}, Refreshed: true}, *v.StatisticsRefresh)
}

// A leaf index with storage parameters of its own would lose them to the
// copy that replaces it, so the online retype refuses before it builds
// anything: the verdict keeps the refusal a change that rebuilds
// partitioned indexes always had, cause partitioned-index-rebuild, naming
// the partitioned index, and the column keeps its type.
func TestRunRefusesAnOnlineRetypeItCannotCarryAnIndexAcross(t *testing.T) {
	pool, schema := retypeOrders(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER INDEX %s.orders_2026_note_idx SET (fillfactor = 70)`, schema))
	require.NoError(t, err)
	before := indexFilenode(t, pool, schema, "orders_2026_note_idx")
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, retypeRunOptions(pool))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, v.Cause)
	assert.Equal(t, []preflight.PartitionedIndex{
		{Name: pgx.Identifier{schema, "orders_note_idx"}.Sanitize(), Kind: preflight.PartitionedIndexPlain},
	}, v.PartitionedIndexes)
	assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2026_note_idx"), "no partition index was rebuilt")
	assert.Equal(t, []string{"orders_2026_note_idx", "orders_2026_pkey", "orders_2027_note_idx", "orders_2027_pkey"},
		partitionIndexNames(t, pool, schema), "no copy was built")
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2026", "note"))
}

// A standalone unique index over the retyped column and the partition key
// is a partitioned index too, and the online retype carries it across:
// each copy is built unique while the partitioned index still enforces
// uniqueness, so the values stay unique throughout, and afterwards a
// duplicate is still refused.
func TestRunRetypesAColumnAUniquePartitionedIndexReadsOnline(t *testing.T) {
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
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.accounts VALUES (1, '2026-03-01', 'a@x')`, schema))
	require.NoError(t, err)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.accounts ALTER COLUMN email TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, retypeRunOptions(pool))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, "accounts_2026", "email"))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.accounts VALUES (2, '2026-03-01', 'a@x')`, schema))
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the duplicate is refused: %v", err)
	assert.Equal(t, "23505", pgErr.Code)
}

// A partitioned primary key over the retyped column is backed by a
// partitioned index, which PostgreSQL ties to its constraint, so the online
// retype cannot replace it with copies: Run refuses the change as
// partitioned-index-rebuild, and the verdict names the key's index with
// kind constraint and the constraint it backs.
func TestRunRefusesARetypeAPrimaryKeyPartitionedIndexReads(t *testing.T) {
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
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "codes_2026", "code"))
}

// With copy-and-swap opened, the same widening still runs as the online
// partitioned retype: copy-and-swap refuses a partitioned parent, so
// opening it changes nothing for this change.
func TestRunRetypesOnlineWithCopySwapOpened(t *testing.T) {
	pool, schema := retypeOrders(t)
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))
	opts := copySwapRunOptions(pool.Config().ConnString(), schema+".orders")
	opts.Connection = dbconn.Config{URL: pool.Config().ConnString()}

	v, err := migrate.Run(t.Context(), pool, st, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, "orders_2026", "note"))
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

// desiredOrdersWithExtra is retypeOrders' table with note widened to
// varchar(20) and a column extra added, which the plan adds ahead of the
// retype.
const desiredOrdersWithExtra = `CREATE TABLE "orders" (
    "id" bigint NOT NULL,
    "day" date NOT NULL,
    "label" character varying(10),
    "note" character varying(20),
    "extra" integer,
    CONSTRAINT "orders_pkey" PRIMARY KEY (id, day)
) PARTITION BY RANGE (day);

CREATE INDEX orders_note_idx ON orders USING btree (note);`

// planExecutions lists the execution of each planned statement, in order.
func planExecutions(report plan.Report) []planner.Execution {
	executions := make([]planner.Execution, 0, len(report.Statements))
	for _, ps := range report.Statements {
		executions = append(executions, ps.Execution)
	}
	return executions
}

// ordersHasColumn reports whether schema.orders has the column.
func ordersHasColumn(t *testing.T, pool *pgxpool.Pool, schema, column string) bool {
	t.Helper()
	var has bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT EXISTS (
		    SELECT FROM pg_attribute
		     WHERE attrelid = format('%I.orders', $1::text)::regclass
		       AND attname = $2
		       AND NOT attisdropped)`,
		schema, column).Scan(&has))
	return has
}

// A partition's index with its own storage parameter is one the online
// retype cannot carry across, since the copy that replaces it would not
// have it. The desired-state door reads that before the plan's first
// statement, so the plan that adds a column and then retypes note is
// refused whole: the ADD COLUMN planned ahead of the retype does not
// commit, and the refusal names the partitioned index, as the run's would.
func TestRunDesiredRefusesAnIndexShapeBeforeAnyStatementRuns(t *testing.T) {
	pool, schema := retypeOrders(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER INDEX %s.orders_2026_note_idx SET (fillfactor = 70)`, schema))
	require.NoError(t, err)

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema:  schema,
		Desired: parseDesired(t, desiredOrdersWithExtra),
	}, retypeRunOptions(pool))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, res.Cause)
	assert.Equal(t, []preflight.PartitionedIndex{{
		Name: pgx.Identifier{schema, "orders_note_idx"}.Sanitize(),
		Kind: preflight.PartitionedIndexPlain,
	}}, res.PartitionedIndexes)
	assert.Equal(t, []planner.Execution{planner.ExecutionAutocommit, planner.ExecutionPartitionedRetype}, planExecutions(res.Plan),
		"the plan adds the column ahead of the retype")
	assert.Empty(t, res.Verdicts, "admission refused the plan before any statement ran")
	assert.False(t, ordersHasColumn(t, pool, schema, "extra"), "the ADD COLUMN planned ahead of the retype did not commit")
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2026", "note"))
}

// The desired-state door reads the same fact: a desired file that widens the
// unindexed column converges natively, and one that widens the column a
// plain partitioned index reads converges through the online partitioned
// retype, which the plan names. Without Options.Connection, which the retype
// dials its table lock session from, the run stops before anything runs.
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

	t.Run("an indexed column converges online", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, desired("character varying(10)", "character varying(20)")),
		}, retypeRunOptions(pool))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		require.Len(t, res.Plan.Statements, 1)
		ps := res.Plan.Statements[0]
		assert.Equal(t, planner.ExecutionPartitionedRetype, ps.Execution, "the plan names the online retype")
		assert.Equal(t, router.BackendNative, ps.Backend)
		for _, table := range []string{"orders", "orders_2026", "orders_2027"} {
			assert.Equal(t, "character varying(20)", columnTypeOf(t, pool, schema, table, "note"), table)
		}
		assert.Equal(t, []string{"orders_2026_note_idx", "orders_2026_pkey", "orders_2027_note_idx", "orders_2027_pkey"},
			partitionIndexNames(t, pool, schema), "each partition index keeps its name")
	})

	// The plan adds a column ahead of the retype, so only the admission's
	// check, not the retype's own, keeps that ADD COLUMN from committing.
	t.Run("an indexed column stops before anything runs without the connection", func(t *testing.T) {
		pool, schema := retypeOrders(t)
		before := indexFilenode(t, pool, schema, "orders_2027_note_idx")
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, desiredOrdersWithExtra),
		}, runOptions())
		require.ErrorIs(t, err, migrate.ErrConnectionRequired)
		assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
		assert.Equal(t, []planner.Execution{planner.ExecutionAutocommit, planner.ExecutionPartitionedRetype}, planExecutions(res.Plan),
			"the plan adds the column ahead of the retype")
		assert.Empty(t, res.Verdicts, "no statement was attempted")
		assert.False(t, ordersHasColumn(t, pool, schema, "extra"), "the ADD COLUMN planned ahead of the retype did not commit")
		assert.Equal(t, before, indexFilenode(t, pool, schema, "orders_2027_note_idx"), "no partition index was rebuilt")
		assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2027", "note"))
	})

	// A primary key's index cannot be replaced by a copy, so the desired
	// file that widens its column keeps the refusal, naming the index, and
	// nothing runs.
	t.Run("a primary key column is refused", func(t *testing.T) {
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
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema: schema,
			Desired: parseDesired(t, `CREATE TABLE "codes" (
    "code" character varying(20) NOT NULL,
    "day" date NOT NULL,
    CONSTRAINT "codes_pkey" PRIMARY KEY (code, day)
) PARTITION BY RANGE (day);`),
		}, retypeRunOptions(pool))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.CausePartitionedIndexRebuild, res.Cause)
		assert.Equal(t, []preflight.PartitionedIndex{{
			Name:       pgx.Identifier{schema, "codes_pkey"}.Sanitize(),
			Kind:       preflight.PartitionedIndexConstraint,
			Constraint: `"codes_pkey"`,
		}}, res.PartitionedIndexes, "the desired-state door names the index the imperative one does")
		require.Len(t, res.Plan.Statements, 1)
		assert.Equal(t, router.BackendCopyAndSwap, res.Plan.Statements[0].Backend, "the plan does not route the retype online")
		assert.Empty(t, res.Plan.Statements[0].Execution)
		assert.Empty(t, res.Verdicts, "admission refused the plan before any statement ran")
		assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "codes_2026", "code"))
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

package executor_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// createSetFor mints the proofs for a create set in schema: one enum type per
// entry of types and one table per desired file in tables, in the order
// given, created by the session role.
func createSetFor(t *testing.T, pool *pgxpool.Pool, schema string, types []string, tables []string) executor.CreateSet {
	t.Helper()
	cr, err := preflight.CheckCreatePrivilegesAs(t.Context(), pool, schema, "")
	require.NoError(t, err)
	set := executor.CreateSet{Role: cr}
	for _, sql := range types {
		st := mustParse(t, sql)
		at, err := preflight.CheckTypeAbsent(t.Context(), pool, schema, st.EnumType().Name)
		require.NoError(t, err)
		set.Types = append(set.Types, executor.CreateSetType{Absent: at, Statement: st})
	}
	for _, sql := range tables {
		ds, err := statement.ParseDesired(sql)
		require.NoError(t, err)
		at, err := preflight.CheckTableAbsent(t.Context(), pool, schema, ds.Table())
		require.NoError(t, err)
		set.Tables = append(set.Tables, executor.CreateSetTable{Absent: at, Desired: ds})
	}
	return set
}

// A change that creates an enum type, a table that uses it, and tables that
// reference each other and a live table runs as one transaction. The types
// run first and each table after the tables it references, whatever order the
// files came in, and every object is created.
func TestExecuteCreateSetCreatesEveryObjectInDependencyOrder(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.accounts (id bigint PRIMARY KEY)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	set := createSetFor(t, pool, schema,
		[]string{"CREATE TYPE order_status AS ENUM ('new', 'paid')"},
		[]string{
			`CREATE TABLE line_items (
				id bigint PRIMARY KEY,
				order_id bigint NOT NULL REFERENCES orders (id)
			);
			CREATE INDEX line_items_order_id_idx ON line_items (order_id);`,
			// orders uses the new type, references the live accounts table,
			// and references itself, which is not a cycle.
			`CREATE TABLE orders (
				id bigint PRIMARY KEY,
				status order_status NOT NULL,
				account_id bigint NOT NULL REFERENCES accounts (id),
				parent_id bigint REFERENCES orders (id)
			);`,
			`CREATE TABLE refunds (
				id bigint PRIMARY KEY,
				line_item_id bigint NOT NULL REFERENCES line_items (id)
			);`,
		})

	rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)

	require.Len(t, rep.Statements, 5)
	assert.Contains(t, rep.Statements[0], "CREATE TYPE")
	assert.Contains(t, rep.Statements[1], "orders")
	assert.Contains(t, rep.Statements[2], "line_items")
	assert.Contains(t, rep.Statements[3], "line_items_order_id_idx")
	assert.Contains(t, rep.Statements[4], "refunds")
	labels, owner, exists := enumTypeState(t, pool, schema, "order_status")
	require.True(t, exists)
	assert.Equal(t, []string{"new", "paid"}, labels)
	assert.Equal(t, set.Role.Role(), owner)
	for _, name := range []string{"orders", "line_items", "line_items_order_id_idx", "refunds"} {
		assert.True(t, relationExists(t, pool, schema, name), "%s exists", name)
	}
}

// A statement that fails part-way through the set rolls back everything the
// set ran before it, so the schema is left as it was and a fresh plan sees
// none of the set's objects.
func TestExecuteCreateSetLeavesNothingWhenAStatementFails(t *testing.T) {
	pool, schema := newPool(t)
	set := createSetFor(t, pool, schema,
		[]string{"CREATE TYPE order_status AS ENUM ('new')"},
		[]string{
			`CREATE TABLE orders (
				id bigint PRIMARY KEY,
				status order_status NOT NULL
			);`,
			// The parser accepts any type name, and the server refuses the
			// unknown one when the statement runs, after the type and orders.
			`CREATE TABLE refunds (
				id bigint PRIMARY KEY,
				order_id bigint REFERENCES orders (id),
				reason no_such_type
			);`,
		})

	_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

	var stepErr *executor.CreateSetStepError
	require.ErrorAs(t, err, &stepErr)
	assert.Equal(t, 3, stepErr.Step)
	assert.Equal(t, 3, stepErr.Total)
	assert.Contains(t, stepErr.SQL, "refunds")
	assert.Contains(t, err.Error(), "nothing was committed")
	_, _, exists := enumTypeState(t, pool, schema, "order_status")
	assert.False(t, exists, "the type rolled back with the set")
	assert.False(t, relationExists(t, pool, schema, "orders"), "the table rolled back with the set")
	assert.False(t, relationExists(t, pool, schema, "refunds"))
}

// Members that cannot all be created are refused before anything runs: two
// tables that reference each other, an enum type named after a table of the
// set, two tables claiming one index name, and a set with nothing in it.
func TestExecuteCreateSetRefusesASetItCannotCreate(t *testing.T) {
	pool, schema := newPool(t)

	t.Run("a foreign key cycle", func(t *testing.T) {
		set := createSetFor(t, pool, schema, nil, []string{
			`CREATE TABLE a (
				id bigint PRIMARY KEY,
				b_id bigint REFERENCES b (id)
			);`,
			`CREATE TABLE b (
				id bigint PRIMARY KEY,
				a_id bigint REFERENCES a (id)
			);`,
		})
		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		var cycle *statement.ForeignKeyCycleError
		require.ErrorAs(t, err, &cycle)
		assert.ElementsMatch(t, []string{"a", "b"}, cycle.Tables)
	})

	t.Run("a type named after a table", func(t *testing.T) {
		set := createSetFor(t, pool, schema,
			[]string{"CREATE TYPE events AS ENUM ('x')"},
			[]string{`CREATE TABLE events (
				id bigint PRIMARY KEY
			);`})
		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrDuplicateCreateName)
	})

	t.Run("two tables claiming one index name", func(t *testing.T) {
		set := createSetFor(t, pool, schema, nil, []string{
			`CREATE TABLE c (
				id bigint PRIMARY KEY,
				n int
			);
			CREATE INDEX shared_idx ON c (n);`,
			`CREATE TABLE d (
				id bigint PRIMARY KEY,
				n int
			);
			CREATE INDEX shared_idx ON d (n);`,
		})
		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrDuplicateCreateName)
	})

	t.Run("an empty set", func(t *testing.T) {
		set := createSetFor(t, pool, schema, nil, nil)
		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrEmptyCreateSet)
	})

	for _, name := range []string{"a", "b", "c", "d", "events", "shared_idx"} {
		assert.False(t, relationExists(t, pool, schema, name), "%s was never created", name)
	}
	_, _, exists := enumTypeState(t, pool, schema, "events")
	assert.False(t, exists)
}

// With a create owner in the proof, the whole set runs under SET LOCAL ROLE,
// so every type and table it creates is born owned by that role.
func TestExecuteCreateSetWithOwner(t *testing.T) {
	pool, schema := newPool(t)
	owner := testutil.NewRole(t, pool, "NOLOGIN")
	// The role will own objects in the schema, so the schema is dropped
	// before the role.
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()),
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		assert.NoError(t, err)
	})
	_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	set := createSetFor(t, pool, schema,
		[]string{"CREATE TYPE order_status AS ENUM ('new')"},
		[]string{`CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL
		);`})
	cr, err := preflight.CheckCreatePrivilegesAs(t.Context(), pool, schema, owner)
	require.NoError(t, err)
	require.True(t, cr.SetsRole())
	set.Role = cr

	_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)

	_, typeOwner, exists := enumTypeState(t, pool, schema, "order_status")
	require.True(t, exists)
	assert.Equal(t, owner, typeOwner)
	var tableOwner string
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT tableowner FROM pg_tables WHERE schemaname = $1 AND tablename = 'orders'", schema).Scan(&tableOwner))
	assert.Equal(t, owner, tableOwner)
}

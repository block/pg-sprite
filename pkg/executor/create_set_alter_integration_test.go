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
)

// alterFor mints the proof for a change the set makes to the live table
// schema.table.
func alterFor(t *testing.T, pool *pgxpool.Pool, schema, table, sql string) executor.CreateSetAlter {
	t.Helper()
	pt, err := preflight.CheckTable(t.Context(), pool, schema, table, preflight.NoSizeLimit)
	require.NoError(t, err)
	return executor.CreateSetAlter{Table: pt, Statement: mustParse(t, sql)}
}

// liveOrders creates the live table orders in schema and returns the
// ALTER TABLE that adds a column of the order_kind type to it.
func liveOrders(t *testing.T, pool *pgxpool.Pool, schema string) string {
	t.Helper()
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.orders (id bigint PRIMARY KEY)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	return fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN kind order_kind", pgx.Identifier{schema}.Sanitize())
}

// A change creates the enum type order_kind and adds a column of it to the
// live table orders. Both run in one transaction, the type first, so the
// change either makes both or neither: the column has its type, and a
// failure leaves no type behind for the next plan to explain.
func TestExecuteCreateSetAddsAColumnOfItsTypeToALiveTable(t *testing.T) {
	t.Run("both commit", func(t *testing.T) {
		pool, schema := newPool(t)
		alter := liveOrders(t, pool, schema)
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail', 'wholesale')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err)

		require.Len(t, rep.Statements, 2)
		assert.Contains(t, rep.Statements[0], "CREATE TYPE")
		assert.Equal(t, alter, rep.Statements[1])
		labels, _, exists := enumTypeState(t, pool, schema, "order_kind")
		require.True(t, exists)
		assert.Equal(t, []string{"retail", "wholesale"}, labels)
		assert.True(t, columnExists(t, pool, schema, "orders", "kind"))
	})

	t.Run("a failed alter leaves no type", func(t *testing.T) {
		pool, schema := newPool(t)
		alter := liveOrders(t, pool, schema)
		// The column already exists, so the ALTER fails after the type ran.
		_, err := pool.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN kind text", pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

		var stepErr *executor.CreateSetStepError
		require.ErrorAs(t, err, &stepErr)
		assert.Equal(t, 2, stepErr.Step)
		assert.Equal(t, 2, stepErr.Total)
		assert.Equal(t, alter, stepErr.SQL)
		_, _, exists := enumTypeState(t, pool, schema, "order_kind")
		assert.False(t, exists, "the type rolled back with the alter")
	})

	t.Run("a column naming the type with its schema", func(t *testing.T) {
		pool, schema := newPool(t)
		liveOrders(t, pool, schema)
		alter := fmt.Sprintf("ALTER TABLE %[1]s.orders ADD COLUMN kind %[1]s.order_kind DEFAULT 'retail', ADD COLUMN note text",
			pgx.Identifier{schema}.Sanitize())
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err, "a qualified column of the set's type is proven against the probe's copy")
		assert.True(t, columnExists(t, pool, schema, "orders", "kind"))
		assert.True(t, columnExists(t, pool, schema, "orders", "note"))
	})

	t.Run("a plain column in an ALTER TABLE of its own", func(t *testing.T) {
		pool, schema := newPool(t)
		alter := liveOrders(t, pool, schema)
		note := fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN note text", pgx.Identifier{schema}.Sanitize())
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter), alterFor(t, pool, schema, "orders", note)}

		_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err, "the table's changes add a column of the set's type, so its plain column joins them")
		assert.True(t, columnExists(t, pool, schema, "orders", "kind"))
		assert.True(t, columnExists(t, pool, schema, "orders", "note"))
	})

	t.Run("a reviewed set lists the alter last", func(t *testing.T) {
		pool, schema := newPool(t)
		alter := liveOrders(t, pool, schema)
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		_, err := executor.ExecuteReviewedCreateSet(t.Context(), pool, set, []string{set.Types[0].Statement.SQL()}, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrCreateSetPlanChanged, "a review that leaves out the alter does not run it")
		assert.False(t, columnExists(t, pool, schema, "orders", "kind"))

		_, err = executor.ExecuteReviewedCreateSet(t.Context(), pool, set, []string{set.Types[0].Statement.SQL(), alter}, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err)
		assert.True(t, columnExists(t, pool, schema, "orders", "kind"))
	})
}

// With a create owner in the proof, the set creates its type as that role
// and alters the live table as the session's own role, which owns the table.
// The type is born owned by the create owner, and the column is added.
func TestExecuteCreateSetAltersALiveTableAsTheSessionRole(t *testing.T) {
	pool, schema := newPool(t)
	owner := testutil.NewRole(t, pool, "NOLOGIN")
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()),
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		assert.NoError(t, err)
	})
	_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	alter := liveOrders(t, pool, schema)
	set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
	cr, err := preflight.CheckCreatePrivilegesAs(t.Context(), pool, schema, owner)
	require.NoError(t, err)
	require.True(t, cr.SetsRole())
	set.Role = cr
	set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

	_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)

	_, typeOwner, exists := enumTypeState(t, pool, schema, "order_kind")
	require.True(t, exists)
	assert.Equal(t, owner, typeOwner)
	assert.True(t, columnExists(t, pool, schema, "orders", "kind"))
}

// A change to a live table runs only against the table its preflight proof
// verified: a proof for another table, or one never minted, refuses the set
// before anything runs.
func TestExecuteCreateSetRefusesAnAlterItsProofDoesNotCover(t *testing.T) {
	pool, schema := newPool(t)
	alter := liveOrders(t, pool, schema)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.accounts (id bigint PRIMARY KEY)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)

	for name, change := range map[string]executor.CreateSetAlter{
		"a proof for another table": alterFor(t, pool, schema, "accounts", alter),
		"no proof":                  {Statement: mustParse(t, alter)},
	} {
		t.Run(name, func(t *testing.T) {
			set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
			set.Alters = []executor.CreateSetAlter{change}

			_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
			require.ErrorIs(t, err, executor.ErrInvariantViolation)
			assert.ErrorContains(t, err, "ST-7")
			_, _, exists := enumTypeState(t, pool, schema, "order_kind")
			assert.False(t, exists, "nothing ran")
		})
	}
}

// A create set adds columns to a live table only when the server proves,
// before the set runs, that each one adds on the catalog alone. A column
// whose type rewrites the table, here a domain with a CHECK, would rewrite
// it under the set's lock, and IF NOT EXISTS would leave a column already
// there in place whatever its type. Both refuse the set with nothing run.
func TestExecuteCreateSetRefusesAnAlterThatIsNotCatalogOnly(t *testing.T) {
	t.Run("a column whose type rewrites the table", func(t *testing.T) {
		pool, schema := newPool(t)
		liveOrders(t, pool, schema)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE DOMAIN %s.positive_quantity AS integer CHECK (VALUE > 0)", pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		alter := fmt.Sprintf("ALTER TABLE %[1]s.orders ADD COLUMN kind order_kind, ADD COLUMN quantity %[1]s.positive_quantity DEFAULT '1'",
			pgx.Identifier{schema}.Sanitize())
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrCreateSetAlter)
		assert.ErrorContains(t, err, `"quantity", which has a type that rewrites`)
		_, _, exists := enumTypeState(t, pool, schema, "order_kind")
		assert.False(t, exists, "nothing ran")
		assert.False(t, columnExists(t, pool, schema, "orders", "kind"))
	})

	t.Run("a column whose type rewrites the table, in an ALTER TABLE of its own", func(t *testing.T) {
		pool, schema := newPool(t)
		alter := liveOrders(t, pool, schema)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE DOMAIN %s.positive_quantity AS integer CHECK (VALUE > 0)", pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		quantity := fmt.Sprintf("ALTER TABLE %[1]s.orders ADD COLUMN quantity %[1]s.positive_quantity DEFAULT '1'", pgx.Identifier{schema}.Sanitize())
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter), alterFor(t, pool, schema, "orders", quantity)}

		_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrCreateSetAlter)
		assert.ErrorContains(t, err, `"quantity", which has a type that rewrites`)
		_, _, exists := enumTypeState(t, pool, schema, "order_kind")
		assert.False(t, exists, "nothing ran")
		assert.False(t, columnExists(t, pool, schema, "orders", "kind"))
		assert.False(t, columnExists(t, pool, schema, "orders", "quantity"))
	})

	t.Run("a column added only if it is missing", func(t *testing.T) {
		pool, schema := newPool(t)
		liveOrders(t, pool, schema)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN kind text", pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		alter := fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN IF NOT EXISTS kind order_kind", pgx.Identifier{schema}.Sanitize())
		set := createSetFor(t, pool, schema, []string{"CREATE TYPE order_kind AS ENUM ('retail')"}, nil)
		set.Alters = []executor.CreateSetAlter{alterFor(t, pool, schema, "orders", alter)}

		_, err = executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.ErrorIs(t, err, executor.ErrCreateSetAlter)
		assert.ErrorContains(t, err, "only if it is missing")
		_, _, exists := enumTypeState(t, pool, schema, "order_kind")
		assert.False(t, exists, "nothing ran")
	})
}

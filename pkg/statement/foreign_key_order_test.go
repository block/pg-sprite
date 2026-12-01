package statement

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseTables(t *testing.T, files ...string) []DesiredSchema {
	t.Helper()
	tables := make([]DesiredSchema, 0, len(files))
	for _, sql := range files {
		ds, err := ParseDesired(sql)
		require.NoError(t, err, sql)
		tables = append(tables, ds)
	}
	return tables
}

func tableNames(tables []DesiredSchema) []string {
	names := make([]string, len(tables))
	for i, ds := range tables {
		names[i] = ds.Table()
	}
	return names
}

// A chain listed against its dependency order comes back with each table
// after the tables it references; an unrelated table keeps its place.
func TestForeignKeyOrderCreatesReferencedTablesFirst(t *testing.T) {
	tables := parseTables(t,
		"CREATE TABLE line_items (id bigint PRIMARY KEY, order_id bigint REFERENCES orders (id));",
		"CREATE TABLE audit (id bigint PRIMARY KEY);",
		"CREATE TABLE orders (id bigint PRIMARY KEY, customer_id bigint REFERENCES customers (id));",
		"CREATE TABLE customers (id bigint PRIMARY KEY, parent_id bigint REFERENCES customers (id), account_id bigint REFERENCES accounts (id));",
	)
	ordered, err := ForeignKeyOrder(tables)
	require.NoError(t, err)
	assert.Equal(t, []string{"customers", "orders", "line_items", "audit"}, tableNames(ordered))
}

func TestForeignKeyOrderRefusesACycle(t *testing.T) {
	tables := parseTables(t,
		"CREATE TABLE a (id bigint PRIMARY KEY, b_id bigint REFERENCES b (id));",
		"CREATE TABLE b (id bigint PRIMARY KEY, c_id bigint REFERENCES c (id));",
		"CREATE TABLE c (id bigint PRIMARY KEY, a_id bigint REFERENCES a (id));",
	)
	_, err := ForeignKeyOrder(tables)
	require.ErrorIs(t, err, ErrForeignKeyCycle)
	cycle, ok := errors.AsType[*ForeignKeyCycleError](err)
	require.True(t, ok)
	assert.Equal(t, []string{"a", "b", "c"}, cycle.Tables)
	assert.EqualError(t, err, "foreign keys among the tables the change creates form a cycle: a references b, b references c, and c references a")
}

func TestForeignKeyOrderRefusesADuplicateTable(t *testing.T) {
	tables := parseTables(t,
		"CREATE TABLE a (id bigint PRIMARY KEY);",
		"CREATE TABLE a (id bigint PRIMARY KEY, name text);",
	)
	_, err := ForeignKeyOrder(tables)
	require.ErrorIs(t, err, ErrDuplicateNewTable)
}

func TestReferencedNewTables(t *testing.T) {
	newTables := parseTables(t,
		"CREATE TABLE teams (id bigint PRIMARY KEY, org_id bigint REFERENCES orgs (id));",
		"CREATE TABLE orgs (id bigint PRIMARY KEY);",
		"CREATE TABLE badges (id bigint PRIMARY KEY);",
		"CREATE TABLE users (id bigint PRIMARY KEY, team_id bigint REFERENCES teams (id), region_id bigint REFERENCES regions (id));",
	)
	users := newTables[3]

	t.Run("reaches new tables transitively in creation order", func(t *testing.T) {
		reached, err := ReferencedNewTables(users, newTables)
		require.NoError(t, err)
		assert.Equal(t, []string{"orgs", "teams"}, tableNames(reached))
	})

	t.Run("a table that references no new table reaches none", func(t *testing.T) {
		reached, err := ReferencedNewTables(newTables[2], newTables)
		require.NoError(t, err)
		assert.Empty(t, reached)
	})

	t.Run("a cycle back to the planned table is refused", func(t *testing.T) {
		withBack := parseTables(t,
			"CREATE TABLE teams (id bigint PRIMARY KEY, owner_id bigint REFERENCES users (id));",
		)
		_, err := ReferencedNewTables(users, withBack)
		cycle, ok := errors.AsType[*ForeignKeyCycleError](err)
		require.True(t, ok, "got %v", err)
		assert.ElementsMatch(t, []string{"users", "teams"}, cycle.Tables)
		assert.Contains(t, err.Error(), "users references teams")
		assert.Contains(t, err.Error(), "teams references users")
	})
}

// A foreign key that names the tables' own schema, REFERENCES app.orders,
// orders its table as an unqualified one does. One that names another schema
// reaches a table outside the list, and a self-reference in either spelling
// is not a dependency.
func TestForeignKeyOrderInFollowsReferencesQualifiedWithTheSchema(t *testing.T) {
	tables := parseTables(t,
		"CREATE TABLE line_items (id bigint PRIMARY KEY, order_id bigint REFERENCES app.orders (id), parent_id bigint REFERENCES app.line_items (id));",
		"CREATE TABLE orders (id bigint PRIMARY KEY, account_id bigint REFERENCES billing.line_items (id));",
	)
	ordered, err := ForeignKeyOrderIn("app", tables)
	require.NoError(t, err)
	assert.Equal(t, []string{"orders", "line_items"}, tableNames(ordered))
	assert.Equal(t, []string{"orders"}, tables[0].ReferencedTablesIn("app"))
	assert.Empty(t, tables[1].ReferencedTablesIn("app"))

	unqualified, err := ForeignKeyOrder(tables)
	require.NoError(t, err)
	assert.Equal(t, []string{"line_items", "orders"}, tableNames(unqualified), "ForeignKeyOrder alone does not read the schema")
}

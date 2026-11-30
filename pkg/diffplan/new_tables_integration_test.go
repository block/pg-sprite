package diffplan_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// newTablesPool returns a pool and a fresh schema holding a live users
// table.
func newTablesPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.users (id bigint PRIMARY KEY, email text)", schema))
	require.NoError(t, err)
	return pool, schema
}

// requireNoLiveTables asserts planning left none of the named tables on the
// live schema.
func requireNoLiveTables(t *testing.T, pool *pgxpool.Pool, schema string, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL", schema+"."+table).Scan(&exists))
		assert.False(t, exists, "planning never creates %s on the live schema", table)
	}
}

// A live table that gains a column referencing a table the same change
// creates plans the key against that table: listed in NewTables, the new
// table is built on the scratch schema from its own file first. Unlisted,
// the referenced table does not exist and the plan fails as before.
func TestPlanAKeyFromALiveTableToATableTheSameChangeCreates(t *testing.T) {
	pool, schema := newTablesPool(t)
	teams := parseDesired(t, "CREATE TABLE teams (id bigint PRIMARY KEY, name text NOT NULL);")
	users := parseDesired(t, "CREATE TABLE users (id bigint PRIMARY KEY, email text, team_id bigint REFERENCES teams (id));")

	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: users})
	require.ErrorIs(t, err, schemadiff.ErrReferencedTableNotFound)
	assert.ErrorContains(t, err, schema+".teams")

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: users, NewTables: []statement.DesiredSchema{teams, users},
	})
	require.NoError(t, err)
	var kinds []schemadiff.ChangeKind
	var addKey string
	for _, st := range report.Statements {
		kinds = append(kinds, st.Kind)
		if st.Kind == schemadiff.ChangeAddForeignKey {
			addKey = st.SQL
		}
	}
	assert.Equal(t, []schemadiff.ChangeKind{schemadiff.ChangeAddColumn, schemadiff.ChangeAddForeignKey}, kinds)
	assert.Contains(t, addKey, "FOREIGN KEY (team_id) REFERENCES "+schema+".teams (id)")
	requireNoLiveTables(t, pool, schema, "teams")
}

// Three new tables chained by foreign keys plan in any file order: each
// referenced new table is built before the tables that reference it. The
// chain also reaches a live table and an enum type the change creates, so
// a new table that references both a new and a live table, and uses a new
// type, is built against all three.
func TestPlanAChainOfTablesTheSameChangeCreates(t *testing.T) {
	pool, schema := newTablesPool(t)
	tier := newEnumType(t, "CREATE TYPE customer_tier AS ENUM ('free', 'paid');")
	lineItems := parseDesired(t, "CREATE TABLE line_items (id bigint PRIMARY KEY, order_id bigint NOT NULL REFERENCES orders (id));")
	orders := parseDesired(t, "CREATE TABLE orders (id bigint PRIMARY KEY, customer_id bigint NOT NULL REFERENCES customers (id), placed_by bigint REFERENCES users (id), customer_code text REFERENCES customers (code));")
	customers := parseDesired(t, `CREATE TABLE customers (id bigint PRIMARY KEY, code text NOT NULL, tier customer_tier NOT NULL);
CREATE UNIQUE INDEX customers_code_key ON customers (code);`)
	newTables := []statement.DesiredSchema{lineItems, orders, customers}

	reached, err := statement.ReferencedNewTables(lineItems, newTables)
	require.NoError(t, err)
	assert.Equal(t, []string{"customers", "orders"}, []string{reached[0].Table(), reached[1].Table()})

	for _, ds := range newTables {
		t.Run(ds.Table(), func(t *testing.T) {
			report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
				Schema: schema, Desired: ds, NewTables: newTables,
				NewEnumTypes: []statement.DesiredEnumType{tier},
			})
			require.NoError(t, err)
			require.NotEmpty(t, report.Statements)
			assert.Contains(t, report.Statements[0].SQL, "CREATE TABLE "+schema+"."+ds.Table())
		})
	}
	requireNoLiveTables(t, pool, schema, "line_items", "orders", "customers")
}

// Two new tables that reference each other have no order the change could
// create them in, so the plan is refused and names both. A live table that
// gains a key to a new table that references it back is the same cycle.
func TestPlanRefusesAForeignKeyCycleAmongNewTables(t *testing.T) {
	pool, schema := newTablesPool(t)
	a := parseDesired(t, "CREATE TABLE a (id bigint PRIMARY KEY, b_id bigint REFERENCES b (id));")
	b := parseDesired(t, "CREATE TABLE b (id bigint PRIMARY KEY, a_id bigint REFERENCES a (id));")
	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: a, NewTables: []statement.DesiredSchema{a, b}})
	cycle, ok := errors.AsType[*statement.ForeignKeyCycleError](err)
	require.True(t, ok, "got %v", err)
	assert.ElementsMatch(t, []string{"a", "b"}, cycle.Tables)
	assert.ErrorIs(t, err, statement.ErrForeignKeyCycle)

	users := parseDesired(t, "CREATE TABLE users (id bigint PRIMARY KEY, email text, team_id bigint REFERENCES teams (id));")
	teams := parseDesired(t, "CREATE TABLE teams (id bigint PRIMARY KEY, owner_id bigint REFERENCES users (id));")
	_, err = diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: users, NewTables: []statement.DesiredSchema{teams}})
	require.ErrorIs(t, err, statement.ErrForeignKeyCycle)
	assert.ErrorContains(t, err, "users references teams")

	selfRef := parseDesired(t, "CREATE TABLE nodes (id bigint PRIMARY KEY, parent_id bigint REFERENCES nodes (id));")
	_, err = diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: selfRef, NewTables: []statement.DesiredSchema{selfRef}})
	require.NoError(t, err, "a table that references itself is not a cycle")
}

// A caller that lists a new table the schema already holds is refused before
// anything is built: planning against the listed file would hide the live
// table. A listed table the desired table does not reach is not checked.
func TestPlanRefusesANewTableTheSchemaAlreadyHolds(t *testing.T) {
	pool, schema := newTablesPool(t)
	staleUsers := parseDesired(t, "CREATE TABLE users (id bigint PRIMARY KEY, name text);")
	orders := parseDesired(t, "CREATE TABLE orders (id bigint PRIMARY KEY, user_id bigint REFERENCES users (id));")
	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: orders, NewTables: []statement.DesiredSchema{staleUsers, orders},
	})
	require.ErrorIs(t, err, preflight.ErrRelationExists)
	assert.ErrorContains(t, err, "new table users that orders references cannot be created")

	notes := parseDesired(t, "CREATE TABLE notes (id bigint PRIMARY KEY);")
	_, err = diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: notes, NewTables: []statement.DesiredSchema{staleUsers, notes},
	})
	require.NoError(t, err)
}

// A referenced new table whose file the server refuses fails the plan of the
// table that references it, naming the new table, and leaves nothing behind.
func TestPlanFailsWhenAReferencedNewTableCannotBeBuilt(t *testing.T) {
	pool, schema := newTablesPool(t)
	teams := parseDesired(t, "CREATE TABLE teams (id bigint PRIMARY KEY, kind team_kind);")
	members := parseDesired(t, "CREATE TABLE members (id bigint PRIMARY KEY, team_id bigint REFERENCES teams (id));")
	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: members, NewTables: []statement.DesiredSchema{teams, members},
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "build new table teams that members references")
	assert.ErrorContains(t, err, "team_kind")
	requireNoLiveTables(t, pool, schema, "teams", "members")
}

// Each referenced new table is built under the path its own file lists, and
// the file that references it runs under its own path again. A new table
// whose file lists the extensions schema can use citext; a referencing file
// that lists no extension schema cannot resolve citext through it.
func TestPlanBuildsEachReferencedNewTableUnderItsOwnPath(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), `
		CREATE SCHEMA extensions;
		CREATE EXTENSION citext WITH SCHEMA extensions`)
	require.NoError(t, err)
	withExtensions := func(sql string) statement.DesiredSchema {
		ds, err := parseDesired(t, sql).WithExtensionSchemas("extensions")
		require.NoError(t, err)
		return ds
	}
	plan := func(desired, teams statement.DesiredSchema) error {
		_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
			Schema: schema, Desired: desired, NewTables: []statement.DesiredSchema{teams, desired},
		})
		return err
	}
	teams := withExtensions("CREATE TABLE teams (id bigint PRIMARY KEY, handle citext NOT NULL);")

	members := parseDesired(t, "CREATE TABLE members (id bigint PRIMARY KEY, team_id bigint REFERENCES teams (id));")
	require.NoError(t, plan(members, teams))

	leaky := parseDesired(t, "CREATE TABLE members (id bigint PRIMARY KEY, team_id bigint REFERENCES teams (id), nick citext);")
	err = plan(leaky, teams)
	require.Error(t, err)
	assert.ErrorContains(t, err, `type "citext" does not exist`)

	widened := withExtensions("CREATE TABLE members (id bigint PRIMARY KEY, team_id bigint REFERENCES teams (id), nick citext);")
	plainTeams := parseDesired(t, "CREATE TABLE teams (id bigint PRIMARY KEY);")
	require.NoError(t, plan(widened, plainTeams))
	requireNoLiveTables(t, pool, schema, "teams", "members")
}

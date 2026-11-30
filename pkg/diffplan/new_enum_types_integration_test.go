package diffplan_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// newEnumType parses a desired enum type file.
func newEnumType(t *testing.T, sql string) statement.DesiredEnumType {
	t.Helper()
	file, err := statement.ParseDesiredFile(sql)
	require.NoError(t, err)
	desired, ok := file.EnumType()
	require.True(t, ok, "the file declares an enum type")
	return desired
}

// A change that creates an enum type and a column of that type plans the
// table against the type the change creates: listed in NewEnumTypes, the
// type is created on the scratch schema before the table's statements run.
// A live table gains the column, and a new table is created with it, a
// plain one and one that also references a live table alike. Without the
// type listed, the scratch build cannot resolve it and the plan fails.
func TestPlanUsesAnEnumTypeTheSameChangeCreates(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.orders (id bigint PRIMARY KEY)", schema))
	require.NoError(t, err)
	status := newEnumType(t, "CREATE TYPE order_status AS ENUM ('new', 'paid');")

	alter := parseDesired(t, "CREATE TABLE orders (id bigint PRIMARY KEY, status order_status);")
	_, err = diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: alter})
	require.Error(t, err, "the scratch build cannot resolve a type the schema lacks")
	assert.Contains(t, err.Error(), "order_status")

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: alter, NewEnumTypes: []statement.DesiredEnumType{status},
	})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	assert.Contains(t, report.Statements[0].SQL, "ADD COLUMN status")
	assert.Contains(t, report.Statements[0].SQL, "order_status")

	plain := parseDesired(t, "CREATE TABLE notes (id bigint PRIMARY KEY, status order_status);")
	_, err = diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: plain})
	require.Error(t, err, "a new table is built on the scratch schema too")
	assert.Contains(t, err.Error(), "order_status")
	report, err = diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: plain, NewEnumTypes: []statement.DesiredEnumType{status},
	})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	assert.Contains(t, report.Statements[0].SQL, "CREATE TABLE")
	assert.Contains(t, report.Statements[0].SQL, "order_status")

	create := parseDesired(t, "CREATE TABLE items (id bigint PRIMARY KEY, order_id bigint REFERENCES orders (id), status order_status);")
	report, err = diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema: schema, Desired: create, NewEnumTypes: []statement.DesiredEnumType{status},
	})
	require.NoError(t, err)
	require.NotEmpty(t, report.Statements)
	assert.Contains(t, report.Statements[0].SQL, "CREATE TABLE")
	assert.Contains(t, report.Statements[0].SQL, "order_status")

	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT to_regtype($1) IS NOT NULL", schema+".order_status").Scan(&exists))
	assert.False(t, exists, "planning never creates the type on the live schema")
}

// A caller that lists a type the schema already holds is refused before
// anything is built: planning against the listed labels would hide the live
// type's, whether the name belongs to a standalone type or to a table's row
// type. A schema that does not exist is refused the same way, since the
// listed type could not be created there.
func TestPlanRefusesANewEnumTypeTheSchemaAlreadyHolds(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.order_status AS ENUM ('new');
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY)`, schema))
	require.NoError(t, err)
	table := parseDesired(t, "CREATE TABLE orders (id bigint PRIMARY KEY, status order_status);")

	for _, tc := range []struct {
		name, schema, typeSQL string
		want                  error
	}{
		{"a standalone type", schema, "CREATE TYPE order_status AS ENUM ('new', 'paid');", preflight.ErrTypeExists},
		{"a table's row type", schema, "CREATE TYPE orders AS ENUM ('new');", preflight.ErrRelationExists},
		{"a missing schema", schema + "_missing", "CREATE TYPE order_status AS ENUM ('new');", preflight.ErrSchemaNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
				Schema: tc.schema, Desired: table, NewEnumTypes: []statement.DesiredEnumType{newEnumType(t, tc.typeSQL)},
			})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

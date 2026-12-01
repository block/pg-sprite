package executor_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
)

// planCreateSet plans a create set in schema app from its files.
func planCreateSet(t *testing.T, types, tables []string) (executor.CreateSetPlan, error) {
	t.Helper()
	var typeStatements []statement.Statement
	for _, sql := range types {
		st, err := statement.ParseOne(sql)
		require.NoError(t, err)
		typeStatements = append(typeStatements, st)
	}
	var desired []statement.DesiredSchema
	for _, sql := range tables {
		ds, err := statement.ParseDesired(sql)
		require.NoError(t, err)
		desired = append(desired, ds)
	}
	return executor.PlanCreateSet("app", typeStatements, desired)
}

// A plan orders a set's tables as execution does: each after the tables of
// the set it references, and a table that references a live table after
// every table that does not, so orders, which references the live accounts
// table, runs after refunds although its file comes first.
func TestPlanCreateSetOrdersTablesAsExecutionDoes(t *testing.T) {
	plan, err := planCreateSet(t,
		[]string{"CREATE TYPE order_status AS ENUM ('new', 'paid')"},
		[]string{
			"CREATE TABLE orders (id bigint PRIMARY KEY, status order_status, account_id bigint REFERENCES accounts (id))",
			"CREATE TABLE refunds (id bigint PRIMARY KEY, status order_status)",
		})
	require.NoError(t, err)
	assert.Equal(t, []string{"refunds", "orders"}, plan.Tables)
	require.Len(t, plan.Statements, 3)
	assert.Contains(t, plan.Statements[0], "order_status")
	assert.Contains(t, plan.Statements[1], "refunds")
	assert.Contains(t, plan.Statements[2], "orders")
}

// A plan refuses, from the statements alone, a set that execution would
// refuse before running any DDL.
func TestPlanCreateSetRefusesWhatExecutionRefuses(t *testing.T) {
	for _, tc := range []struct {
		name          string
		types, tables []string
		wantIs        error
		wantErr       string
	}{
		{
			name:  "two tables claiming one index name",
			types: []string{"CREATE TYPE order_status AS ENUM ('new')"},
			tables: []string{
				"CREATE TABLE orders (id bigint PRIMARY KEY, status order_status); CREATE INDEX shared_idx ON orders (status)",
				"CREATE TABLE refunds (id bigint PRIMARY KEY, status order_status); CREATE INDEX shared_idx ON refunds (status)",
			},
			wantIs:  executor.ErrDuplicateCreateName,
			wantErr: `"shared_idx" is claimed by both table "orders" and table "refunds"`,
		},
		{
			name:    "a type named after a table of the set",
			types:   []string{"CREATE TYPE orders AS ENUM ('new')"},
			tables:  []string{"CREATE TABLE orders (id bigint PRIMARY KEY)"},
			wantIs:  executor.ErrDuplicateCreateName,
			wantErr: `enum type "orders" has the name of table "orders"`,
		},
		{
			name:    "a type created twice",
			types:   []string{"CREATE TYPE order_status AS ENUM ('new')", "CREATE TYPE app.order_status AS ENUM ('paid')"},
			wantIs:  executor.ErrDuplicateCreateName,
			wantErr: "type app.order_status is created twice",
		},
		{
			name:    "a type in another schema",
			types:   []string{"CREATE TYPE billing.order_status AS ENUM ('new')"},
			wantIs:  executor.ErrInvariantViolation,
			wantErr: `the create set in schema "app" creates type "billing"."order_status" in another schema`,
		},
		{
			name:   "a column with the row type of another table of the set",
			tables: []string{"CREATE TABLE orders (id bigint PRIMARY KEY)", "CREATE TABLE refunds (id bigint PRIMARY KEY, original orders)"},
			wantIs: executor.ErrCreateSetRowTypeColumn,
		},
		{
			name:   "nothing to create",
			wantIs: executor.ErrEmptyCreateSet,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planCreateSet(t, tc.types, tc.tables)
			require.Error(t, err)
			if tc.wantIs != nil {
				assert.ErrorIs(t, err, tc.wantIs)
			}
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

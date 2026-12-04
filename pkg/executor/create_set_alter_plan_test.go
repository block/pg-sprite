package executor_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
)

// planCreateSetWithAlters plans a create set in schema app that creates the
// order_kind enum type, the tables in tables, and the changes in alters.
func planCreateSetWithAlters(t *testing.T, tables, alters []string) (executor.CreateSetPlan, error) {
	t.Helper()
	typ, err := statement.ParseOne(`CREATE TYPE order_kind AS ENUM ('retail', 'wholesale')`)
	require.NoError(t, err)
	var desired []statement.DesiredSchema
	for _, sql := range tables {
		ds, err := statement.ParseDesired(sql)
		require.NoError(t, err)
		desired = append(desired, ds)
	}
	var changes []statement.Statement
	for _, sql := range alters {
		st, err := statement.ParseOne(sql)
		require.NoError(t, err)
		changes = append(changes, st)
	}
	return executor.PlanCreateSetWithAlters("app", []statement.Statement{typ}, desired, changes)
}

// A change that creates an enum type and adds a column of it to a table the
// target already holds plans the type, then every new table, then the column,
// so the column's type exists when the ALTER runs.
func TestPlanCreateSetWithAltersRunsTheAltersLast(t *testing.T) {
	plan, err := planCreateSetWithAlters(t,
		[]string{`CREATE TABLE returns (id bigint PRIMARY KEY, kind order_kind);`},
		[]string{
			`ALTER TABLE app.orders ADD COLUMN kind order_kind`,
			`ALTER TABLE app.invoices ADD COLUMN kind app.order_kind DEFAULT 'retail', ADD COLUMN note text`,
		})
	require.NoError(t, err)

	require.Len(t, plan.Statements, 4)
	assert.Contains(t, plan.Statements[0], "CREATE TYPE")
	assert.Contains(t, plan.Statements[1], "returns")
	assert.Equal(t, "ALTER TABLE app.orders ADD COLUMN kind order_kind", plan.Statements[2])
	assert.Equal(t, "ALTER TABLE app.invoices ADD COLUMN kind app.order_kind DEFAULT 'retail', ADD COLUMN note text", plan.Statements[3])
	assert.Equal(t, []string{"returns"}, plan.Tables, "an altered table is not one the set creates")
}

// A differ writes one ALTER TABLE per added column, so a plain column added
// beside a column of the new type arrives as a statement of its own. The
// table's changes are judged together: the table adds a column of the new
// type, so its plain column runs in the set too. A table whose changes add no
// column of the new type is still refused, naming the table.
func TestPlanCreateSetWithAltersJudgesATablesChangesTogether(t *testing.T) {
	plan, err := planCreateSetWithAlters(t, nil, []string{
		`ALTER TABLE app.orders ADD COLUMN kind order_kind`,
		`ALTER TABLE app.orders ADD COLUMN note text`,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"ALTER TABLE app.orders ADD COLUMN note text"}, plan.Statements[len(plan.Statements)-1:])

	_, err = planCreateSetWithAlters(t, nil, []string{
		`ALTER TABLE app.orders ADD COLUMN kind order_kind`,
		`ALTER TABLE app.invoices ADD COLUMN note text`,
	})
	require.ErrorIs(t, err, executor.ErrCreateSetAlter)
	assert.ErrorContains(t, err, "the changes to app.invoices add no column of a type the set creates")
}

// A change to a live table joins the set only when it adds plain columns of a
// type the set creates. Anything that would scan or rewrite the table, build
// an index, or reach outside the set's schema while the set holds the table's
// lock is refused before anything runs.
func TestPlanCreateSetWithAltersRefusesAnAlterTheSetCannotRun(t *testing.T) {
	tests := []struct {
		name  string
		alter string
	}{
		{"drops a column", `ALTER TABLE app.orders ADD COLUMN kind order_kind, DROP COLUMN note`},
		{"adds a foreign key", `ALTER TABLE app.orders ADD COLUMN kind order_kind, ADD COLUMN account_id bigint REFERENCES app.accounts (id)`},
		{"adds a unique column", `ALTER TABLE app.orders ADD COLUMN kind order_kind UNIQUE`},
		{"adds a check", `ALTER TABLE app.orders ADD COLUMN kind order_kind CHECK (kind <> 'retail')`},
		{"computes a default", `ALTER TABLE app.orders ADD COLUMN kind order_kind, ADD COLUMN seen timestamptz DEFAULT now()`},
		{"adds the column only if it is missing", `ALTER TABLE app.orders ADD COLUMN IF NOT EXISTS kind order_kind`},
		{"adds NOT NULL with no default", `ALTER TABLE app.orders ADD COLUMN kind order_kind NOT NULL`},
		{"adds a generated column", `ALTER TABLE app.orders ADD COLUMN kind order_kind, ADD COLUMN doubled bigint GENERATED ALWAYS AS (id * 2) STORED`},
		{"uses no type of the set", `ALTER TABLE app.orders ADD COLUMN note text`},
		{"uses a type of that name in another schema", `ALTER TABLE app.orders ADD COLUMN kind billing.order_kind`},
		{"alters a table in another schema", `ALTER TABLE billing.orders ADD COLUMN kind app.order_kind`},
		{"alters an unqualified table", `ALTER TABLE orders ADD COLUMN kind order_kind`},
		{"alters a table the set creates", `ALTER TABLE app.returns ADD COLUMN kind order_kind`},
		{"is not an ALTER TABLE", `CREATE INDEX orders_id_idx ON app.orders (id)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := planCreateSetWithAlters(t,
				[]string{`CREATE TABLE returns (id bigint PRIMARY KEY);`},
				[]string{tt.alter})
			assert.ErrorIs(t, err, executor.ErrCreateSetAlter)
		})
	}
}

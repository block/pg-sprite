package planner_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
)

// ordersFacts is the live orders table the cases below run against:
// orders(id bigint, name varchar(50), qty integer, legacy text COLLATE "C").
func ordersFacts() planner.Facts {
	return planner.Facts{
		ColumnTypes: map[string]string{
			"id":     "bigint",
			"name":   "character varying(50)",
			"qty":    "integer",
			"legacy": "text",
		},
		ColumnCollations: map[string]string{"legacy": `pg_catalog."C"`},
	}
}

// rowTypeOpsOf parses sql and returns, as kind and column, the operations
// RowTypeOps keeps against the live orders table.
func rowTypeOpsOf(t *testing.T, sql string) []statement.Op {
	t.Helper()
	ops, err := statement.ParseOps(sql)
	require.NoError(t, err)
	var kept []statement.Op
	for _, op := range planner.RowTypeOps(ops, ordersFacts()) {
		kept = append(kept, statement.Op{Kind: op.Kind, Column: op.Column})
	}
	return kept
}

// Each change the live table really takes counts: a new column, a column it
// has dropped, and a retype to another type.
func TestRowTypeOpsKeepsRealChanges(t *testing.T) {
	assert.Equal(t, []statement.Op{
		{Kind: statement.OpAddColumn, Column: "note"},
		{Kind: statement.OpDropColumn, Column: "qty"},
		{Kind: statement.OpAlterColumnType, Column: "name"},
	}, rowTypeOpsOf(t, `ALTER TABLE orders
    ADD COLUMN note text,
    DROP COLUMN qty,
    ALTER COLUMN name TYPE varchar(100)`))
}

// A rename of a column the table has to a free name changes the row type;
// a rename of a missing column, or onto a column the table has, is refused
// by the server and changes nothing.
func TestRowTypeOpsKeepsOnlyARenameTheServerRuns(t *testing.T) {
	ops, err := statement.ParseOps(`ALTER TABLE orders RENAME COLUMN legacy TO memo`)
	require.NoError(t, err)
	kept := planner.RowTypeOps(ops, ordersFacts())
	require.Len(t, kept, 1)
	assert.Equal(t, statement.OpRenameColumn, kept[0].Kind)
	assert.Equal(t, "legacy", kept[0].Column)
	assert.Equal(t, "memo", kept[0].Name)

	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders RENAME COLUMN nonexistent TO memo`))
	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders RENAME COLUMN legacy TO qty`))
}

// ADD COLUMN IF NOT EXISTS of a column the table has and DROP COLUMN IF
// EXISTS of one it lacks are skipped by the server, so neither changes the
// row type.
func TestRowTypeOpsLeavesOutIfExistsNoOps(t *testing.T) {
	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders ADD COLUMN IF NOT EXISTS name text`))
	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders DROP COLUMN IF EXISTS nonexistent`))
}

// A retype to the type the column already has changes nothing: varchar(50)
// is format_type's character varying(50). A type whose two spellings the
// planner does not map onto each other, such as integer and the grammar's
// int4, cannot be proven the same, so its retype counts: the advisory errs
// toward warning.
func TestRowTypeOpsLeavesOutRetypeToTheLiveType(t *testing.T) {
	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders ALTER COLUMN name TYPE varchar(50)`))
	assert.Equal(t, []statement.Op{{Kind: statement.OpAlterColumnType, Column: "qty"}},
		rowTypeOpsOf(t, `ALTER TABLE orders ALTER COLUMN qty TYPE integer`))
}

// A retype to the live type that changes the collation changes the
// column's field all the same: naming another collation, and leaving out
// the COLLATE clause on a column with a collation of its own, which resets
// it. Naming the live collation keeps it.
func TestRowTypeOpsCountsACollationChangeOnTheLiveType(t *testing.T) {
	assert.Equal(t, []statement.Op{{Kind: statement.OpAlterColumnType, Column: "name"}},
		rowTypeOpsOf(t, `ALTER TABLE orders ALTER COLUMN name TYPE varchar(50) COLLATE "C"`))
	assert.Equal(t, []statement.Op{{Kind: statement.OpAlterColumnType, Column: "legacy"}},
		rowTypeOpsOf(t, `ALTER TABLE orders ALTER COLUMN legacy TYPE text`))
	assert.Empty(t, rowTypeOpsOf(t, `ALTER TABLE orders ALTER COLUMN legacy TYPE text COLLATE "C"`))
}

// A column dropped and added back in one statement is a new column after
// the drop, so both count, and a retype of a column the statement added
// has no live type to compare with, so it counts too.
func TestRowTypeOpsFollowsEarlierOperations(t *testing.T) {
	assert.Equal(t, []statement.Op{
		{Kind: statement.OpDropColumn, Column: "legacy"},
		{Kind: statement.OpAddColumn, Column: "legacy"},
	}, rowTypeOpsOf(t, `ALTER TABLE orders
    DROP COLUMN legacy,
    ADD COLUMN legacy varchar(40)`))
	assert.Equal(t, []statement.Op{
		{Kind: statement.OpAddColumn, Column: "note"},
		{Kind: statement.OpAlterColumnType, Column: "note"},
	}, rowTypeOpsOf(t, `ALTER TABLE orders
    ADD COLUMN note text,
    ALTER COLUMN note TYPE varchar(40)`))
}

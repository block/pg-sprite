package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// alterAdvisories parses sql the way the alter dry run does and returns the
// row-type-change advisories it reports.
func alterAdvisories(t *testing.T, sql string) []Advisory {
	t.Helper()
	ops, err := statement.ParseOps(sql)
	require.NoError(t, err)
	return AlterRowTypeAdvisories(ops)
}

// An added column changes the row type a SELECT * returns.
func TestAlterRowTypeAdvisoriesAddColumn(t *testing.T) {
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnAdded}},
		alterAdvisories(t, `ALTER TABLE orders ADD COLUMN note text`))
}

// A dropped column leaves every result that included it.
func TestAlterRowTypeAdvisoriesDropColumn(t *testing.T) {
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnDropped}},
		alterAdvisories(t, `ALTER TABLE orders DROP COLUMN note`))
}

// A retype changes the column's field type, whether it relabels in place or
// rewrites through copy-and-swap: the statement alone decides the advisory.
func TestAlterRowTypeAdvisoriesAlterColumnType(t *testing.T) {
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "name", Change: ColumnRetyped}},
		alterAdvisories(t, `ALTER TABLE orders ALTER COLUMN name TYPE varchar(100)`))
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "user_id", Change: ColumnRetyped}},
		alterAdvisories(t, `ALTER TABLE orders ALTER COLUMN user_id TYPE bigint`))
}

// A statement with several operations reports each operation that adds,
// drops, or retypes a column, in statement order, and nothing for its other
// operations, such as the SET DEFAULT and SET NOT NULL on columns it also
// adds or retypes.
func TestAlterRowTypeAdvisoriesMultipleOperations(t *testing.T) {
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryRowTypeChange, Column: "legacy", Change: ColumnDropped},
		{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnAdded},
		{Kind: AdvisoryRowTypeChange, Column: "qty", Change: ColumnRetyped},
	}, alterAdvisories(t, `ALTER TABLE orders
    DROP COLUMN legacy,
    ADD COLUMN note text,
    ALTER COLUMN note SET DEFAULT '',
    ALTER COLUMN qty TYPE bigint,
    ALTER COLUMN qty SET NOT NULL,
    ADD CONSTRAINT orders_qty_check CHECK (qty > 0)`))
}

// Dropping a column and adding one back under its name reports both
// changes, in order: the column leaves the row type and comes back with
// the new type.
func TestAlterRowTypeAdvisoriesDropAndAddSameColumnReportsBoth(t *testing.T) {
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnDropped},
		{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnAdded},
	},
		alterAdvisories(t, `ALTER TABLE orders
    DROP COLUMN note,
    ADD COLUMN note varchar(40)`))
}

// A renamed column keeps its type, but the result of a SELECT * now names
// it differently, and a statement naming its old name no longer resolves,
// so the rename reports the column by its new name and carries the old one.
func TestAlterRowTypeAdvisoriesRenameColumnNamesTheNewName(t *testing.T) {
	assert.Equal(t, []Advisory{{Kind: AdvisoryRowTypeChange, Column: "memo", PreviousColumn: "note", Change: ColumnRenamed}},
		alterAdvisories(t, `ALTER TABLE orders RENAME COLUMN note TO memo`))
}

// PostgreSQL's grammar takes RENAME COLUMN only as a statement of its own,
// so a rename never shares a statement with an add: each is planned, and
// reported, on its own.
func TestAlterRowTypeAdvisoriesRenameCannotShareAStatement(t *testing.T) {
	_, err := statement.ParseOps(`ALTER TABLE orders
    RENAME COLUMN note TO memo,
    ADD COLUMN tag text`)
	require.Error(t, err)
}

// An index, a constraint, a default, and a NOT NULL keep every column and
// its type, so they report none.
func TestAlterRowTypeAdvisoriesNoneWhenColumnsKeepTheirTypes(t *testing.T) {
	for _, sql := range []string{
		`CREATE INDEX orders_user_id_idx ON orders (user_id)`,
		`ALTER TABLE orders ADD CONSTRAINT orders_qty_check CHECK (qty > 0)`,
		`ALTER TABLE orders ALTER COLUMN note SET DEFAULT ''`,
		`ALTER TABLE orders ALTER COLUMN note SET NOT NULL`,
	} {
		assert.Empty(t, alterAdvisories(t, sql), sql)
	}
}

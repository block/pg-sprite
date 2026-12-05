package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// CreatedRelationNames claims a table's name with its implicit names, an
// index's explicit name, the names an ALTER TABLE's added constraints and
// sequences take first, and the new name of a renamed index, table, or
// sequence. A name the server invents outright, and a
// statement that adds no relation, claim nothing.
func TestCreatedRelationNames(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{name: "qualified create table", sql: "CREATE TABLE app.tiered (id bigint PRIMARY KEY, code text UNIQUE)", want: []string{"tiered", "tiered_pkey", "tiered_code_key"}},
		{name: "qualified named index", sql: "CREATE INDEX CONCURRENTLY dup_idx ON app.orders USING btree (id)", want: []string{"dup_idx"}},
		{name: "unnamed index", sql: "CREATE INDEX ON app.orders (id)"},
		{name: "added serial column", sql: "ALTER TABLE app.orders ADD COLUMN n serial", want: []string{"orders_n_seq"}},
		{name: "added named primary key", sql: "ALTER TABLE app.orders ADD CONSTRAINT orders_pk PRIMARY KEY (id)", want: []string{"orders_pk"}},
		{name: "constraint renaming its index", sql: "ALTER TABLE app.orders ADD CONSTRAINT orders_code_key UNIQUE USING INDEX orders_code_idx", want: []string{"orders_code_key"}},
		{name: "constraint keeping its index's name", sql: "ALTER TABLE app.orders ADD CONSTRAINT orders_code_idx UNIQUE USING INDEX orders_code_idx"},
		{name: "check constraint", sql: "ALTER TABLE app.orders ADD CONSTRAINT orders_positive CHECK (id > 0)"},
		{name: "identity sequence named into another schema", sql: "ALTER TABLE app.orders ADD COLUMN n bigint GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME other.n_seq)"},
		{name: "alter index", sql: "ALTER INDEX app.dup_idx SET (fillfactor = 70)"},
		{name: "drop index", sql: "DROP INDEX CONCURRENTLY app.dup_idx"},
		{name: "enum label", sql: "ALTER TYPE app.order_status ADD VALUE 'pending'"},
		{name: "renamed index", sql: "ALTER INDEX app.orders_old_idx RENAME TO orders_new_idx", want: []string{"orders_new_idx"}},
		{name: "renamed table", sql: "ALTER TABLE app.orders RENAME TO purchases", want: []string{"purchases"}},
		{name: "renamed sequence", sql: "ALTER SEQUENCE app.orders_id_seq RENAME TO purchases_id_seq", want: []string{"purchases_id_seq"}},
		{name: "renamed column", sql: "ALTER TABLE app.orders RENAME COLUMN code TO sku"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := statement.CreatedRelationNames(tt.sql)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// A renamed constraint renames its index only when it has one, which the
// statement does not show, so CreatedRelationNames refuses it rather than
// claim a name the server may never take, or miss one it does.
func TestCreatedRelationNamesRefusesAConstraintRename(t *testing.T) {
	_, err := statement.CreatedRelationNames("ALTER TABLE app.orders RENAME CONSTRAINT orders_code_key TO orders_sku_key")
	require.ErrorIs(t, err, statement.ErrConstraintRenameRelation)
	assert.Contains(t, err.Error(), "orders_code_key")
}

// CreatedRelationNames reads one statement; a script is refused rather
// than read in part.
func TestCreatedRelationNamesRefusesMultipleStatements(t *testing.T) {
	_, err := statement.CreatedRelationNames("CREATE INDEX a_idx ON t (a); CREATE INDEX b_idx ON t (b)")
	require.ErrorIs(t, err, statement.ErrNotOneStatement)
}

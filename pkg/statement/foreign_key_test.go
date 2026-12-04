package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A desired file may declare foreign keys in both grammar forms. The parse
// lists the tables they reference so the scratch build can stand each one
// in before the CREATE TABLE runs.
func TestParseDesiredAdmitsForeignKeys(t *testing.T) {
	ds, err := ParseDesired(`
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			user_id bigint REFERENCES users (id),
			store_id bigint,
			FOREIGN KEY (store_id) REFERENCES stores (id) ON DELETE CASCADE
		)`)
	require.NoError(t, err)
	assert.Equal(t, "orders", ds.Table())
	assert.True(t, ds.HasForeignKeys())
	assert.Equal(t, []string{"stores", "users"}, ds.ReferencedTables())
}

// Two foreign keys into one table need one stand-in, so the referenced table
// is listed once.
func TestParseDesiredListsEachReferencedTableOnce(t *testing.T) {
	ds, err := ParseDesired(`
		CREATE TABLE transfers (
			id bigint PRIMARY KEY,
			from_account bigint REFERENCES accounts (id),
			to_account bigint REFERENCES accounts (id)
		)`)
	require.NoError(t, err)
	assert.Equal(t, []string{"accounts"}, ds.ReferencedTables())
}

// A self-reference binds to the table the desired file itself creates, so it
// needs no stand-in; the file still declares a foreign key.
func TestParseDesiredSelfReferenceNeedsNoStandIn(t *testing.T) {
	ds, err := ParseDesired(`
		CREATE TABLE node (
			id bigint PRIMARY KEY,
			parent_id bigint REFERENCES node (id)
		)`)
	require.NoError(t, err)
	assert.True(t, ds.HasForeignKeys())
	assert.Empty(t, ds.ReferencedTables())
}

// A table without foreign keys references nothing.
func TestParseDesiredWithoutForeignKeys(t *testing.T) {
	ds, err := ParseDesired(`
		CREATE TABLE users (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	assert.False(t, ds.HasForeignKeys())
	assert.Empty(t, ds.ReferencedTables())
}

// A row-security file declares its table's foreign keys like any desired
// file, and lists the tables they reference for the scratch build's
// stand-ins.
func TestParseDesiredWithRowSecurityAdmitsForeignKeys(t *testing.T) {
	d, err := ParseDesiredWithRowSecurity(`
		CREATE TABLE documents (
			id bigint PRIMARY KEY,
			owner_id bigint REFERENCES users (id),
			user_id uuid REFERENCES auth.users (id) ON DELETE CASCADE
		);
		ALTER TABLE documents ENABLE ROW LEVEL SECURITY`)
	require.NoError(t, err)
	definition := d.TableDefinition()
	assert.True(t, definition.HasForeignKeys())
	assert.Equal(t, []string{"users"}, definition.ReferencedTables())
	assert.Equal(t, []TableName{{Schema: "auth", Name: "users"}}, definition.ForeignReferencedTables())
	assert.Empty(t, d.ForeignKeySchemas())
	assert.Equal(t, []string{"auth"}, d.WithForeignKeySchemas("auth").ForeignKeySchemas())
}

// The create path reads Op.ForeignKey to refuse a new table that declares a
// foreign key; a table without one carries no flag.
func TestParseOpsMarksCreateTableForeignKey(t *testing.T) {
	ops, err := ParseOps(`
		CREATE TABLE public.orders (
			id bigint PRIMARY KEY,
			user_id bigint REFERENCES users (id)
		)`)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.True(t, ops[0].ForeignKey)

	ops, err = ParseOps(`
		CREATE TABLE public.users (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.False(t, ops[0].ForeignKey)
}

// A planned foreign-key add names its referenced table in the target schema,
// so the statement binds the same table whatever search_path runs it. A
// reference the statement already qualifies is kept, and a constraint that
// is not a foreign key is untouched.
func TestQualifyForeignKeyReferences(t *testing.T) {
	cases := []struct {
		name, sql, want string
	}{
		{
			"unqualified reference takes the target schema",
			`ALTER TABLE app.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)`,
			`ALTER TABLE app.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES app.users (id)`,
		},
		{
			"qualified reference is kept",
			`ALTER TABLE app.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES other.users(id)`,
			`ALTER TABLE app.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES other.users (id)`,
		},
		{
			"check constraint is untouched",
			`ALTER TABLE app.orders ADD CONSTRAINT orders_qty_check CHECK (qty > 0)`,
			`ALTER TABLE app.orders ADD CONSTRAINT orders_qty_check CHECK (qty > 0)`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := QualifyForeignKeyReferences(tc.sql, "app")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := QualifyForeignKeyReferences(`CREATE INDEX i ON t (a)`, "app")
	require.ErrorIs(t, err, ErrDisallowedStatement)
}

// Adding a foreign key locks the table it references, so the executor reads
// the referenced tables from both grammar forms of a CREATE TABLE and an
// ALTER TABLE, each once, as spelled.
func TestForeignKeyReferencedTables(t *testing.T) {
	tables, err := ForeignKeyReferencedTables(`ALTER TABLE orders
		ADD CONSTRAINT orders_user_fk FOREIGN KEY (user_id) REFERENCES app.users (id) NOT VALID,
		ADD COLUMN store_id bigint REFERENCES stores (id),
		ADD CONSTRAINT orders_buyer_fk FOREIGN KEY (buyer_id) REFERENCES app.users (id) NOT VALID`)
	require.NoError(t, err)
	assert.Equal(t, []TableName{{Schema: "app", Name: "users"}, {Name: "stores"}}, tables)

	tables, err = ForeignKeyReferencedTables(`CREATE TABLE orders (id bigint PRIMARY KEY,
		user_id bigint REFERENCES users (id), FOREIGN KEY (id) REFERENCES app.ledgers (id))`)
	require.NoError(t, err)
	assert.Equal(t, []TableName{{Name: "users"}, {Schema: "app", Name: "ledgers"}}, tables)

	tables, err = ForeignKeyReferencedTables(`ALTER TABLE orders ADD COLUMN note text`)
	require.NoError(t, err)
	assert.Empty(t, tables)
	tables, err = ForeignKeyReferencedTables(`DROP TABLE orders`)
	require.NoError(t, err)
	assert.Empty(t, tables)
}

// A foreign-key definition read back from the server names the stand-in its
// scratch build referenced. Retargeting it changes only that schema, where
// the parser places the reference, and leaves every other byte as printed,
// including a column that happens to share the stand-in's name.
func TestRetargetForeignKeyDefinition(t *testing.T) {
	got, err := RetargetForeignKeyDefinition(
		"FOREIGN KEY (standin, user_id) REFERENCES standin.users(standin, id) ON DELETE CASCADE NOT VALID",
		"standin", `"Auth"`)
	require.NoError(t, err)
	assert.Equal(t,
		`FOREIGN KEY (standin, user_id) REFERENCES "Auth".users(standin, id) ON DELETE CASCADE NOT VALID`, got)
}

// A definition whose reference is not qualified by the expected schema, or
// that is not a foreign key at all, is refused rather than left unchanged.
func TestRetargetForeignKeyDefinitionRefusesOtherReferences(t *testing.T) {
	for name, def := range map[string]string{
		"unqualified":  "FOREIGN KEY (user_id) REFERENCES users(id)",
		"other schema": "FOREIGN KEY (user_id) REFERENCES auth.users(id)",
		"quoted":       `FOREIGN KEY (user_id) REFERENCES "standin".users(id)`,
		"not a key":    "CHECK (user_id > 0)",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := RetargetForeignKeyDefinition(def, "standin", "auth")
			require.ErrorIs(t, err, ErrForeignKeyReferenceNotFound)
		})
	}
}

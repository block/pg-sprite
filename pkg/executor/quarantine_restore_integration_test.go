package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// quarantineForRestore quarantines schema.table into quarantine and returns
// the foreign keys the quarantine drops, read from the same model the
// reviewed definition is rendered from, as a caller keeps them.
func quarantineForRestore(t *testing.T, pool *pgxpool.Pool, schema, table, quarantine string) []executor.QuarantinedForeignKey {
	t.Helper()
	m, err := schemadiff.Introspect(t.Context(), pool, schema, table)
	require.NoError(t, err)
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, table, schemadiff.DroppedTableDefinition(m), quarantine))
	return executor.QuarantinedForeignKeys(m)
}

func restoreTable(t *testing.T, pool *pgxpool.Pool, schema, table, quarantine string, keys []executor.QuarantinedForeignKey) error {
	t.Helper()
	return executor.ExecuteRestoreQuarantinedTable(t.Context(), pool, schema, table, quarantine, keys, dropTableBudget, executor.DefaultRetryPolicy())
}

// relationOID reads the OID of the relation schema.name.
func relationOID(t *testing.T, pool *pgxpool.Pool, schema, name string) uint32 {
	t.Helper()
	var oid uint32
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT c.oid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&oid))
	return oid
}

// constraintValidated reports whether the constraint name on schema.table
// is validated.
func constraintValidated(t *testing.T, pool *pgxpool.Pool, schema, table, name string) bool {
	t.Helper()
	var validated bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT convalidated FROM pg_constraint WHERE conrelid = $1::regclass AND conname = $2`,
		schema+"."+table, name).Scan(&validated))
	return validated
}

// A quarantined table restored comes back whole, the same relation it was:
//
//	CREATE TABLE parent (id int PRIMARY KEY);
//	CREATE TABLE t (
//	    id        serial PRIMARY KEY,
//	    parent_id int REFERENCES parent,
//	    qty       int
//	);
//	CREATE INDEX t_qty_idx ON t (qty);
//	CREATE STATISTICS t_stats ON parent_id, qty FROM t;
//
// After the quarantine and the restore t has its OID, its row, its indexes,
// its owned sequence, and its statistics object back in the source schema,
// and the foreign key to parent the quarantine dropped is there again and
// validated. The quarantine schema stays, empty.
func TestExecuteRestoreQuarantinedTableBringsTheTableBackWhole(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.parent (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.t (
			id        serial PRIMARY KEY,
			parent_id int REFERENCES %[1]s.parent,
			qty       int
		);
		CREATE INDEX t_qty_idx ON %[1]s.t (qty);
		CREATE STATISTICS %[1]s.t_stats ON parent_id, qty FROM %[1]s.t;
		INSERT INTO %[1]s.parent VALUES (1);
		INSERT INTO %[1]s.t (parent_id, qty) VALUES (1, 5)`, schema))
	require.NoError(t, err)
	oid := relationOID(t, pool, schema, "t")
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "t", quarantine)
	require.Equal(t, []executor.QuarantinedForeignKey{{Name: "t_parent_id_fkey", Definition: "FOREIGN KEY (parent_id) REFERENCES parent(id)"}}, keys)

	require.NoError(t, restoreTable(t, pool, schema, "t", quarantine, keys))
	assert.Equal(t, oid, relationOID(t, pool, schema, "t"), "the restored table is the quarantined relation")
	for _, name := range []string{"t", "t_id_seq", "t_pkey", "t_qty_idx"} {
		assert.True(t, relationExists(t, pool, schema, name), "%s is back in the source schema", name)
		assert.False(t, relationExists(t, pool, quarantine, name), "%s left the quarantine", name)
	}
	var statSchema string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT n.nspname FROM pg_statistic_ext s JOIN pg_namespace n ON n.oid = s.stxnamespace
		WHERE s.stxrelid = $1 AND s.stxname = 't_stats'`, oid).Scan(&statSchema))
	assert.Equal(t, schema, statSchema, "the statistics object is back beside the table")
	var qty int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT qty FROM %s.t WHERE parent_id = 1`, schema)).Scan(&qty))
	assert.Equal(t, 5, qty, "the row is back")
	assert.True(t, constraintValidated(t, pool, schema, "t", "t_parent_id_fkey"), "the foreign key is back and validated")
	assert.True(t, schemaExists(t, pool, quarantine), "the quarantine schema stays, empty")
}

// A parent row deleted while the table was quarantined fails the foreign
// key's validation. The table stays restored with the key NOT VALID, so it
// holds for new writes, and the restore reports the key by name with the
// server's foreign key violation (SQLSTATE 23503) beneath it.
//
//	CREATE TABLE parent (id int PRIMARY KEY);
//	CREATE TABLE t (parent_id int REFERENCES parent);
//	-- quarantine t, then:
//	DELETE FROM parent WHERE id = 2;
func TestExecuteRestoreQuarantinedTableLeavesAKeyOverADeletedParentNotValid(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.parent (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.t (
			parent_id int REFERENCES %[1]s.parent
		);
		INSERT INTO %[1]s.parent VALUES (1), (2);
		INSERT INTO %[1]s.t VALUES (1), (2)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "t", quarantine)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DELETE FROM %s.parent WHERE id = 2`, schema))
	require.NoError(t, err, "the quarantine dropped the key, so the parent row deletes")

	err = restoreTable(t, pool, schema, "t", quarantine, keys)
	notValidated, ok := errors.AsType[*executor.RestoredForeignKeyNotValidatedError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, "t_parent_id_fkey", notValidated.Constraint)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error is reachable")
	assert.Equal(t, "23503", pgErr.Code)
	assert.Equal(t, executor.CodeQuarantineRestoreForeignKeyNotValid, executor.OutcomeCode(err))
	assert.True(t, relationExists(t, pool, schema, "t"), "the table stays restored")
	assert.False(t, constraintValidated(t, pool, schema, "t", "t_parent_id_fkey"), "the key stays NOT VALID")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.t VALUES (3)`, schema))
	require.Error(t, err, "the NOT VALID key holds for new writes")
}

// A foreign key reviewed NOT VALID, over a row its parent does not have,
// comes back NOT VALID: the restore adds it without checking the rows and
// never validates it, so the orphan row restores with it.
//
//	CREATE TABLE parent (id int PRIMARY KEY);
//	CREATE TABLE t (parent_id int);
//	INSERT INTO t VALUES (99);
//	ALTER TABLE t ADD CONSTRAINT t_fk FOREIGN KEY (parent_id) REFERENCES parent (id) NOT VALID;
func TestExecuteRestoreQuarantinedTableKeepsAKeyReviewedNotValid(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.parent (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.t (
			parent_id int
		);
		INSERT INTO %[1]s.t VALUES (99);
		ALTER TABLE %[1]s.t
			ADD CONSTRAINT t_fk FOREIGN KEY (parent_id) REFERENCES %[1]s.parent (id) NOT VALID`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "t", quarantine)

	require.NoError(t, restoreTable(t, pool, schema, "t", quarantine, keys))
	assert.True(t, constraintExists(t, pool, schema, "t", "t_fk"), "the key is added back")
	assert.False(t, constraintValidated(t, pool, schema, "t", "t_fk"), "a key reviewed NOT VALID stays NOT VALID")
}

// referencedTable reads the table the foreign key name on schema.table
// references, schema-qualified.
func referencedTable(t *testing.T, pool *pgxpool.Pool, schema, table, name string) string {
	t.Helper()
	var referenced string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT n.nspname || '.' || c.relname
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.confrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE con.conrelid = $1::regclass AND con.conname = $2`,
		schema+"."+table, name).Scan(&referenced))
	return referenced
}

// createPublicTable creates public.name with one row, id 7, and drops it at
// cleanup; the name carries the test's schema so parallel tests never share
// it.
func createPublicTable(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE public.%[1]s (
			id int PRIMARY KEY
		);
		INSERT INTO public.%[1]s VALUES (7)`, name))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `DROP TABLE IF EXISTS public.`+name+` CASCADE`)
		assert.NoError(t, err)
	})
}

// A foreign key to a table in public is reviewed without the schema, as
// the server prints a table it finds on the search_path the plan reads
// under, the table's schema then public. A table of the same name made in
// the table's own schema during retention comes first on that path; the
// restore still adds the key to the public table it referenced, and
// validates it there.
//
//	CREATE TABLE public.customers (id int PRIMARY KEY);
//	CREATE TABLE orders (id int, customer_id int REFERENCES public.customers (id));
//	-- quarantine orders, then:
//	CREATE TABLE customers (id int PRIMARY KEY);
func TestExecuteRestoreQuarantinedTableKeepsAKeyOnThePublicTableItReferenced(t *testing.T) {
	pool, schema := newPool(t)
	customers := "customers_" + schema
	createPublicTable(t, pool, customers)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id          int,
			customer_id int REFERENCES public.%[2]s (id)
		);
		INSERT INTO %[1]s.orders VALUES (1, 7)`, schema, customers))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "orders", quarantine)
	require.Len(t, keys, 1)
	assert.Equal(t, "public", keys[0].ReferencedSchema)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.%[2]s (
			id int PRIMARY KEY
		)`, schema, customers))
	require.NoError(t, err)

	require.NoError(t, restoreTable(t, pool, schema, "orders", quarantine, keys))
	assert.Equal(t, "public."+customers, referencedTable(t, pool, schema, "orders", keys[0].Name))
	assert.True(t, constraintValidated(t, pool, schema, "orders", keys[0].Name))
}

// A foreign key to a table in public that a table of the same name in the
// table's own schema hid when the plan read it is reviewed with the
// schema. That table is gone by the restore; the key still names the
// public table, and its definition read back under the validation's lock
// still matches the reviewed one, so it validates.
//
//	CREATE TABLE public.customers (id int PRIMARY KEY);
//	CREATE TABLE customers (id int PRIMARY KEY);
//	CREATE TABLE orders (id int, customer_id int REFERENCES public.customers (id));
//	-- quarantine orders, then:
//	DROP TABLE customers;
func TestExecuteRestoreQuarantinedTableValidatesAKeyReviewedWithItsSchema(t *testing.T) {
	pool, schema := newPool(t)
	customers := "customers_" + schema
	createPublicTable(t, pool, customers)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.%[2]s (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.orders (
			id          int,
			customer_id int REFERENCES public.%[2]s (id)
		);
		INSERT INTO %[1]s.orders VALUES (1, 7)`, schema, customers))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "orders", quarantine)
	require.Len(t, keys, 1)
	require.Contains(t, keys[0].Definition, "public."+customers, "the hidden table is reviewed with its schema")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %s.%s`, schema, customers))
	require.NoError(t, err)

	require.NoError(t, restoreTable(t, pool, schema, "orders", quarantine, keys))
	assert.Equal(t, "public."+customers, referencedTable(t, pool, schema, "orders", keys[0].Name))
	assert.True(t, constraintValidated(t, pool, schema, "orders", keys[0].Name))
}

// A table made under the quarantined table's name since the quarantine
// keeps the name. The restore never moves the table in beside it: it is
// refused, the quarantined table stays in the quarantine, and no foreign
// key is added to either table.
//
//	CREATE TABLE parent (id int PRIMARY KEY);
//	CREATE TABLE t (parent_id int REFERENCES parent);
//	-- quarantine t, then:
//	CREATE TABLE t (note text);
func TestExecuteRestoreQuarantinedTableRefusesANameTaken(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.parent (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.t (
			parent_id int REFERENCES %[1]s.parent
		)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	keys := quarantineForRestore(t, pool, schema, "t", quarantine)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			note text
		)`, schema))
	require.NoError(t, err)
	newcomer := relationOID(t, pool, schema, "t")

	err = restoreTable(t, pool, schema, "t", quarantine, keys)
	require.ErrorIs(t, err, executor.ErrRestoreNameTaken)
	assert.Equal(t, executor.CodeQuarantineRestoreNameTaken, executor.OutcomeCode(err))
	assert.Equal(t, newcomer, relationOID(t, pool, schema, "t"), "the table that took the name keeps it")
	assert.True(t, relationExists(t, pool, quarantine, "t"), "the quarantined table stays quarantined")
	assert.False(t, constraintExists(t, pool, quarantine, "t", "t_parent_id_fkey"), "no key was added")
}

package executor_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

func quarantineTable(t *testing.T, pool *pgxpool.Pool, schema, table, definition, quarantine string) error {
	t.Helper()
	return executor.ExecuteQuarantineTable(t.Context(), pool, schema, table, definition, quarantine, dropTableBudget, executor.DefaultRetryPolicy())
}

// schemaExists reports whether a schema named name exists.
func schemaExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, name).Scan(&exists))
	return exists
}

// dropSchemaAtCleanup drops the quarantine schema name, and the table in
// it, when the test ends.
func dropSchemaAtCleanup(t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `DROP SCHEMA IF EXISTS `+pgx.Identifier{name}.Sanitize()+` CASCADE`)
		assert.NoError(t, err)
	})
}

// A quarantined table keeps everything a drop would discard, under its own
// names, in a schema of its own:
//
//	CREATE TABLE parent (id int PRIMARY KEY);
//	CREATE TABLE t (
//	    id        serial PRIMARY KEY,
//	    parent_id int REFERENCES parent,
//	    qty       int CHECK (qty > 0)
//	);
//	CREATE INDEX t_qty_idx ON t (qty);
//
// After the quarantine the source schema has no t, t_id_seq, or t_qty_idx;
// the quarantine schema has all three under the same names, with the row
// and the foreign key to parent, which stays where it is. Moving the table
// back with one ALTER TABLE ... SET SCHEMA restores it whole.
func TestExecuteQuarantineTableMovesTheTableWithEverythingItOwns(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.parent (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.t (
			id        serial PRIMARY KEY,
			parent_id int REFERENCES %[1]s.parent,
			qty       int CHECK (qty > 0)
		);
		CREATE INDEX t_qty_idx ON %[1]s.t (qty);
		INSERT INTO %[1]s.parent VALUES (1);
		INSERT INTO %[1]s.t (parent_id, qty) VALUES (1, 5)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)

	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	for _, name := range []string{"t", "t_id_seq", "t_pkey", "t_qty_idx"} {
		assert.False(t, relationExists(t, pool, schema, name), "%s left the source schema", name)
		assert.True(t, relationExists(t, pool, quarantine, name), "%s is in the quarantine under its own name", name)
	}
	assert.True(t, relationExists(t, pool, schema, "parent"), "the referenced table stays")
	var qty int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT qty FROM %s.t WHERE parent_id = 1`, quarantine)).Scan(&qty))
	assert.Equal(t, 5, qty, "the row is kept")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.t SET SCHEMA %s`, quarantine, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.t (parent_id, qty) VALUES (1, 6)`, schema))
	require.NoError(t, err, "the restored table takes writes, its owned sequence back beside it")
	assert.True(t, relationExists(t, pool, schema, "t_id_seq"))
	assert.True(t, relationExists(t, pool, schema, "t_qty_idx"))
}

// Each quarantine has a schema of its own, so a table of the same name
// quarantined twice — dropped, made again, and dropped again — keeps both
// copies with every name intact, where one shared schema would refuse the
// second t_pkey and t_id_seq.
func TestExecuteQuarantineTableKeepsTwoTablesOfOneName(t *testing.T) {
	pool, schema := newPool(t)
	create := fmt.Sprintf(`
		CREATE TABLE %s.t (
			id serial PRIMARY KEY
		)`, schema)
	first, second := schema+"_q1", schema+"_q2"
	dropSchemaAtCleanup(t, pool, first)
	dropSchemaAtCleanup(t, pool, second)

	for _, quarantine := range []string{first, second} {
		_, err := pool.Exec(t.Context(), create)
		require.NoError(t, err)
		require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	}
	for _, quarantine := range []string{first, second} {
		assert.True(t, relationExists(t, pool, quarantine, "t"))
		assert.True(t, relationExists(t, pool, quarantine, "t_pkey"))
		assert.True(t, relationExists(t, pool, quarantine, "t_id_seq"))
	}
}

// A view that reads the table makes the server refuse its drop, and the
// move would carry the view along into the quarantine, where the cleanup's
// drop would refuse it later. The quarantine tries the drop first, so it
// is refused as the drop is, with the same error, and moves nothing: the
// table and the view stay, and no quarantine schema is left behind.
//
//	CREATE TABLE t (id int PRIMARY KEY, note text);
//	CREATE VIEW t_notes AS SELECT note FROM t;
func TestExecuteQuarantineTableRefusesATableAViewReads(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
			id   int PRIMARY KEY,
			note text
		);
		CREATE VIEW %[1]s.t_notes AS SELECT note FROM %[1]s.t`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"

	err = quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedTableHasDependents)
	assert.Equal(t, executor.CodeDroppedTableHasDependents, executor.OutcomeCode(err))
	assert.True(t, relationExists(t, pool, schema, "t"))
	assert.True(t, relationExists(t, pool, schema, "t_notes"))
	assert.False(t, schemaExists(t, pool, quarantine), "a refused quarantine creates no schema")
}

// Another table's foreign key to the table, reviewed with it, also makes
// the drop refuse, and so the quarantine; the move would leave the child's
// foreign key pointing at the quarantined copy.
//
//	CREATE TABLE t (id int PRIMARY KEY);
//	CREATE TABLE child (t_id int REFERENCES t);
func TestExecuteQuarantineTableRefusesATableAnotherTableReferences(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
			id int PRIMARY KEY
		);
		CREATE TABLE %[1]s.child (
			t_id int REFERENCES %[1]s.t
		)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"

	err = quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedTableHasDependents)
	assert.True(t, relationExists(t, pool, schema, "t"))
	assert.False(t, schemaExists(t, pool, quarantine))
}

// A table that changed after planning is refused as the drop refuses it,
// before anything is created or moved.
func TestExecuteQuarantineTableRefusesATableThatChanged(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	definition := plannedTableDefinition(t, pool, schema, "t")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.t ADD COLUMN extra int`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"

	err = quarantineTable(t, pool, schema, "t", definition, quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedObjectDrift)
	assert.True(t, relationExists(t, pool, schema, "t"))
	assert.False(t, schemaExists(t, pool, quarantine))
}

// A quarantine schema that already exists is another quarantine's, or
// someone else's, and the table is not moved in beside what it holds.
func TestExecuteQuarantineTableRefusesASchemaThatExists(t *testing.T) {
	pool, schema := newPool(t)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
			id int PRIMARY KEY
		);
		CREATE SCHEMA %[2]s`, schema, quarantine))
	require.NoError(t, err)

	err = quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine)
	require.ErrorIs(t, err, executor.ErrQuarantineSchemaExists)
	assert.True(t, relationExists(t, pool, schema, "t"))
	assert.False(t, relationExists(t, pool, quarantine, "t"))
}

// A quarantine schema that is missing, is the table's own schema, or is
// longer than the 63 bytes the server keeps of a name is refused before
// the database is touched, so the table is never moved under a name other
// than the one the caller records.
func TestExecuteQuarantineTableRejectsBadQuarantineNames(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.t (id int PRIMARY KEY)`, schema))
	require.NoError(t, err)
	definition := plannedTableDefinition(t, pool, schema, "t")

	for name, quarantine := range map[string]string{
		"empty":      "",
		"own schema": schema,
		"64 bytes":   strings.Repeat("q", 64),
		"multibyte":  strings.Repeat("é", 32),
	} {
		err := quarantineTable(t, pool, schema, "t", definition, quarantine)
		require.ErrorIs(t, err, executor.ErrInvariantViolation, name)
	}
	assert.True(t, relationExists(t, pool, schema, "t"))
}

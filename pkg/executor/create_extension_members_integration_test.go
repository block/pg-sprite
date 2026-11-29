package executor_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A create runs the file's statements with its extension schemas on the
// search path, so an unqualified name there can bind to whatever the schema
// holds. When it binds to an application's own function rather than an
// extension's, the create refuses before it commits and leaves no table;
// a column of an extension's type, and an array of it, still creates.
func TestExecuteCreateRefusesANonExtensionObjectInAnExtensionSchema(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE SCHEMA extensions;
		CREATE EXTENSION citext WITH SCHEMA extensions;
		CREATE FUNCTION extensions.make_id() RETURNS bigint LANGUAGE sql AS 'SELECT 1'`)
	require.NoError(t, err)
	schema := testutil.NewSchema(t, pool)

	create := func(table, sql string) error {
		at, err := preflight.CheckTableAbsent(t.Context(), pool, schema, table)
		require.NoError(t, err)
		cr, err := preflight.CheckCreatePrivileges(t.Context(), pool, schema)
		require.NoError(t, err)
		ds, err := desired(t, sql).WithExtensionSchemas("extensions")
		require.NoError(t, err)
		_, err = executor.ExecuteCreate(t.Context(), pool, at, cr, ds, createBudget, executor.DefaultRetryPolicy())
		return err
	}

	err = create("accounts", "CREATE TABLE accounts (id bigint PRIMARY KEY DEFAULT make_id(), email citext)")
	refusal, ok := errors.AsType[*schemadiff.NonExtensionObjectError](err)
	require.True(t, ok, "want a refusal, got %v", err)
	assert.Equal(t, "extensions", refusal.Schema)
	assert.Contains(t, refusal.Object, "make_id()")
	assert.False(t, relationExists(t, pool, schema, "accounts"), "a refused create leaves no table")

	require.NoError(t, create("members", "CREATE TABLE members (id bigint PRIMARY KEY, email citext, tags citext[])"))
	assert.True(t, relationExists(t, pool, schema, "members"))
}

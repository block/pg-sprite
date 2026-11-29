package schemadiff_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// Every enum type of a schema is listed with its labels in sort order, a
// label added BEFORE another in its place, and a type with no labels with
// none. An enum in another schema is not listed, and neither is a type of
// another kind.
func TestListEnumTypes(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	other := testutil.NewSchema(t, pool)
	qualified := pgx.Identifier{schema}.Sanitize()

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.status AS ENUM ('new', 'done');
		ALTER TYPE %[1]s.status ADD VALUE 'paid' BEFORE 'done';
		CREATE TYPE %[1]s."Order Kind" AS ENUM ('it''s', 'gift');
		CREATE TYPE %[1]s.empty AS ENUM ();
		CREATE DOMAIN %[1]s.email AS text;
		CREATE TYPE %[2]s.elsewhere AS ENUM ('x');`, qualified, pgx.Identifier{other}.Sanitize()))
	require.NoError(t, err)

	types, err := schemadiff.ListEnumTypes(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.EnumType{
		{Schema: schema, Name: "Order Kind", Labels: []string{"it's", "gift"}},
		{Schema: schema, Name: "empty", Labels: []string{}},
		{Schema: schema, Name: "status", Labels: []string{"new", "paid", "done"}},
	}, types)

	none, err := schemadiff.ListEnumTypes(t.Context(), pool, "no_such_schema")
	require.NoError(t, err)
	assert.Empty(t, none)
}

// An enum type an extension owns comes with its extension, so it is not
// listed. Only the extension's owner may add a type to it: a server whose
// admin connection does not own the extensions it creates refuses, and the
// test is skipped there.
func TestListEnumTypesLeavesOutExtensionMembers(t *testing.T) {
	// An extension is database-wide, so this test has a database of its own.
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	qualified := pgx.Identifier{schema}.Sanitize()

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.status AS ENUM ('new');
		CREATE TYPE %[1]s.owned AS ENUM ('a');
		CREATE EXTENSION citext WITH SCHEMA %[1]s;`, qualified))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER EXTENSION citext ADD TYPE %s.owned`, qualified))
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "42501" {
		t.Skip("adding a type to an extension needs the extension's owner; the server refused")
	}
	require.NoError(t, err)

	types, err := schemadiff.ListEnumTypes(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.EnumType{{Schema: schema, Name: "status", Labels: []string{"new"}}}, types)
}

// A rendered enum type is a desired file the parser admits as that type,
// and planning it against the live type it came from changes nothing.
func TestRenderEnumTypeRoundTrips(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.status AS ENUM ('new', 'paid', 'done');
		CREATE TYPE %[1]s."Order Kind" AS ENUM ('it''s', 'gift');`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)

	types, err := schemadiff.ListEnumTypes(t.Context(), pool, schema)
	require.NoError(t, err)
	require.Len(t, types, 2)
	assert.Equal(t, `CREATE TYPE "Order Kind" AS ENUM ('it''s', 'gift');`+"\n", schemadiff.RenderEnumType(types[0]))
	assert.Equal(t, "CREATE TYPE status AS ENUM ('new', 'paid', 'done');\n", schemadiff.RenderEnumType(types[1]))

	for _, live := range types {
		file, err := statement.ParseDesiredFile(schemadiff.RenderEnumType(live))
		require.NoError(t, err, live.Name)
		desired, ok := file.EnumType()
		require.True(t, ok, "%s is admitted as an enum type file", live.Name)
		assert.Equal(t, live.Name, desired.Name())
		assert.Equal(t, live.Labels, desired.Labels())
		changes, err := schemadiff.DiffEnumType(live, desired)
		require.NoError(t, err, live.Name)
		assert.Empty(t, changes, "%s plans no change against the type it came from", live.Name)
	}
}

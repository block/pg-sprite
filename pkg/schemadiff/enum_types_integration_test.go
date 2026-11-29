package schemadiff_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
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
// listed. Only the extension's owner may add a type to it, so the test uses
// lo, a trusted extension the creating role owns. Supabase installs citext
// as its own superuser instead, which the test role cannot act as.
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
		CREATE EXTENSION lo WITH SCHEMA %[1]s;
		ALTER EXTENSION lo ADD TYPE %[1]s.owned;`, qualified))
	require.NoError(t, err)

	types, err := schemadiff.ListEnumTypes(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.EnumType{{Schema: schema, Name: "status", Labels: []string{"new"}}}, types)
}

// The server stores the empty label, which a desired file cannot declare,
// so a schema holding a type with it fails the listing with the type named,
// rather than yielding a file the parser refuses.
func TestListEnumTypesRefusesTheEmptyLabel(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.status AS ENUM ('new');
		ALTER TYPE %[1]s.status ADD VALUE '';`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)

	_, err = schemadiff.ListEnumTypes(t.Context(), pool, schema)
	require.ErrorIs(t, err, statement.ErrEnumLabel)
	assert.ErrorContains(t, err, fmt.Sprintf(`enum type "status" in schema %q has the empty label`, schema))

	_, parseErr := statement.ParseDesiredFile(schemadiff.RenderEnumType(schemadiff.EnumType{Schema: schema, Name: "status", Labels: []string{"new", ""}}))
	require.ErrorIs(t, parseErr, statement.ErrEnumLabel, "the file the listing declines to yield is one the parser refuses")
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

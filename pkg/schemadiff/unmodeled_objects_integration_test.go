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
)

// Every object a desired file cannot declare is listed by kind and name: a
// standalone sequence an application calls itself, a view, a domain, a
// function, and the rest. What the model carries is not: tables, the
// sequences their serial and identity columns own, enum types, and the
// pieces PostgreSQL creates inside another object, such as a range type's
// multirange and constructors. Extension members belong to their extension
// and are not listed either.
func TestListUnmodeledObjects(t *testing.T) {
	// An extension is database-wide, so this test has a database of its own.
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	qualified := pgx.Identifier{schema}.Sanitize()

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.customer (id bigserial PRIMARY KEY, ref bigint GENERATED ALWAYS AS IDENTITY, n bigint);
		CREATE TYPE %[1]s.status AS ENUM ('new', 'done');
		CREATE SEQUENCE %[1]s.customer_seq INCREMENT BY 50;
		CREATE SEQUENCE %[1]s.claimed_seq;
		ALTER SEQUENCE %[1]s.claimed_seq OWNED BY %[1]s.customer.n;
		CREATE VIEW %[1]s.customer_view AS SELECT id FROM %[1]s.customer;
		CREATE MATERIALIZED VIEW %[1]s.customer_counts AS SELECT count(*) AS n FROM %[1]s.customer;
		CREATE DOMAIN %[1]s.email AS text CHECK (VALUE LIKE '%%@%%');
		CREATE TYPE %[1]s.pair AS (a integer, b integer);
		CREATE TYPE %[1]s.floatrange AS RANGE (subtype = float8);
		CREATE COLLATION %[1]s.ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
		CREATE FUNCTION %[1]s.touch(a integer, b text) RETURNS integer LANGUAGE sql AS 'SELECT a';
		CREATE EXTENSION citext WITH SCHEMA %[1]s;`, qualified))
	require.NoError(t, err)

	objects, err := schemadiff.ListUnmodeledObjects(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.UnmodeledObject{
		{Kind: schemadiff.UnmodeledCollation, Name: "ci"},
		{Kind: schemadiff.UnmodeledCompositeType, Name: "pair"},
		{Kind: schemadiff.UnmodeledDomain, Name: "email"},
		{Kind: schemadiff.UnmodeledFunction, Name: "touch(a integer, b text)"},
		{Kind: schemadiff.UnmodeledMaterializedView, Name: "customer_counts"},
		{Kind: schemadiff.UnmodeledRangeType, Name: "floatrange"},
		{Kind: schemadiff.UnmodeledSequence, Name: "customer_seq"},
		{Kind: schemadiff.UnmodeledView, Name: "customer_view"},
	}, objects)
}

// A schema holding only tables lists nothing, and a schema that does not
// exist lists nothing rather than failing.
func TestListUnmodeledObjectsEmpty(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id serial PRIMARY KEY)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	objects, err := schemadiff.ListUnmodeledObjects(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Empty(t, objects)

	objects, err = schemadiff.ListUnmodeledObjects(t.Context(), pool, "no_such_schema")
	require.NoError(t, err)
	assert.Empty(t, objects)
}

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
// standalone sequence an application calls itself, a sequence OWNED BY a
// column whose default does not call it, a view, a partition, a domain, a
// function, a trigger, and the rest. A partition is listed whether it is a
// leaf or partitioned in turn, and so is each of its own partitions. What the model carries is not: tables, the
// sequences their serial and identity columns own, enum types, and the
// pieces PostgreSQL creates inside another object, such as a range type's
// multirange and constructors, a view's defining rule, a foreign key's
// triggers, a partitioned table's trigger cloned onto its partitions, and
// the array type of every type. Extension members belong to their
// extension and are not listed either. A type in the schema is named unqualified
// inside a function's or operator's name, whatever the session's
// search_path.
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
		CREATE EXTENSION citext WITH SCHEMA %[1]s;
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, customer_id bigint REFERENCES %[1]s.customer (id), updated_at timestamptz);
		CREATE FUNCTION %[1]s.stamp() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.updated_at := now(); RETURN NEW; END';
		CREATE TRIGGER orders_stamp BEFORE UPDATE ON %[1]s.orders FOR EACH ROW EXECUTE FUNCTION %[1]s.stamp();
		CREATE RULE orders_no_delete AS ON DELETE TO %[1]s.orders DO INSTEAD NOTHING;
		CREATE TABLE %[1]s.ev (at date NOT NULL, updated_at timestamptz) PARTITION BY RANGE (at);
		CREATE TABLE %[1]s.ev_2026 PARTITION OF %[1]s.ev FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.ev_2027 PARTITION OF %[1]s.ev FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') PARTITION BY RANGE (at);
		CREATE TABLE %[1]s.ev_2027_h1 PARTITION OF %[1]s.ev_2027 FOR VALUES FROM ('2027-01-01') TO ('2027-07-01');
		CREATE TRIGGER ev_stamp BEFORE UPDATE ON %[1]s.ev FOR EACH ROW EXECUTE FUNCTION %[1]s.stamp();
		CREATE STATISTICS %[1]s.customer_ref_n (dependencies) ON ref, n FROM %[1]s.customer;
		CREATE FUNCTION %[1]s.valid(e %[1]s.email) RETURNS boolean LANGUAGE sql AS 'SELECT true';
		CREATE FUNCTION %[1]s.email_eq(a %[1]s.email, b %[1]s.email) RETURNS boolean LANGUAGE sql AS 'SELECT a::text = b::text';
		CREATE OPERATOR %[1]s.=== (LEFTARG = %[1]s.email, RIGHTARG = %[1]s.email, FUNCTION = %[1]s.email_eq);
		CREATE TEXT SEARCH CONFIGURATION %[1]s.english_unaccent (COPY = pg_catalog.english);
		CREATE TEXT SEARCH DICTIONARY %[1]s.plain_dict (TEMPLATE = pg_catalog.simple);
		CREATE CONVERSION %[1]s.latin1_to_utf8 FOR 'LATIN1' TO 'UTF8' FROM pg_catalog.iso8859_1_to_utf8;`, qualified))
	require.NoError(t, err)

	objects, err := schemadiff.ListUnmodeledObjects(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.UnmodeledObject{
		{Kind: schemadiff.UnmodeledCollation, Name: "ci"},
		{Kind: schemadiff.UnmodeledCompositeType, Name: "pair"},
		{Kind: schemadiff.UnmodeledConversion, Name: "latin1_to_utf8"},
		{Kind: schemadiff.UnmodeledDomain, Name: "email"},
		{Kind: schemadiff.UnmodeledFunction, Name: "email_eq(a email, b email)"},
		{Kind: schemadiff.UnmodeledFunction, Name: "stamp()"},
		{Kind: schemadiff.UnmodeledFunction, Name: "touch(a integer, b text)"},
		{Kind: schemadiff.UnmodeledFunction, Name: "valid(e email)"},
		{Kind: schemadiff.UnmodeledMaterializedView, Name: "customer_counts"},
		{Kind: schemadiff.UnmodeledOperator, Name: "===(email, email)"},
		{Kind: schemadiff.UnmodeledPartition, Name: "ev_2026"},
		{Kind: schemadiff.UnmodeledPartition, Name: "ev_2027"},
		{Kind: schemadiff.UnmodeledPartition, Name: "ev_2027_h1"},
		{Kind: schemadiff.UnmodeledRangeType, Name: "floatrange"},
		{Kind: schemadiff.UnmodeledRule, Name: "orders_no_delete on orders"},
		{Kind: schemadiff.UnmodeledSequence, Name: "claimed_seq"},
		{Kind: schemadiff.UnmodeledSequence, Name: "customer_seq"},
		{Kind: schemadiff.UnmodeledStatistics, Name: "customer_ref_n"},
		{Kind: schemadiff.UnmodeledTextSearchConfiguration, Name: "english_unaccent"},
		{Kind: schemadiff.UnmodeledTextSearchDictionary, Name: "plain_dict"},
		{Kind: schemadiff.UnmodeledTrigger, Name: "ev_stamp on ev"},
		{Kind: schemadiff.UnmodeledTrigger, Name: "orders_stamp on orders"},
		{Kind: schemadiff.UnmodeledView, Name: "customer_view"},
	}, objects)
}

// A foreign table attached as a partition is listed once, as the foreign
// table it is, not again as a partition. Creating the foreign-data wrapper
// it needs takes a superuser, which a shared server may not grant.
func TestListUnmodeledObjectsListsAForeignPartitionOnce(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a foreign-data wrapper, which takes a superuser")
	// A foreign-data wrapper and its server are database-wide, so this test
	// has a database of its own.
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FOREIGN DATA WRAPPER archive_fdw;
		CREATE SERVER archive FOREIGN DATA WRAPPER archive_fdw;
		CREATE TABLE %[1]s.ev (at date NOT NULL) PARTITION BY RANGE (at);
		CREATE FOREIGN TABLE %[1]s.ev_2020 PARTITION OF %[1]s.ev FOR VALUES FROM ('2020-01-01') TO ('2021-01-01') SERVER archive;
		CREATE TABLE %[1]s.ev_2026 PARTITION OF %[1]s.ev FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)

	objects, err := schemadiff.ListUnmodeledObjects(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.UnmodeledObject{
		{Kind: schemadiff.UnmodeledForeignTable, Name: "ev_2020"},
		{Kind: schemadiff.UnmodeledPartition, Name: "ev_2026"},
	}, objects)
}

// An operator class is listed with its access method, and so is an
// operator family made on its own. The family CREATE OPERATOR CLASS makes
// under the class's own name comes with the class and is not listed.
// Creating either takes a superuser, which a shared server may not grant.
func TestListUnmodeledObjectsNamesOperatorClassesAndFamilies(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates an operator class and an operator family, which take a superuser")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE OPERATOR CLASS %[1]s.int4_plain_ops FOR TYPE integer USING btree AS
		    OPERATOR 1 pg_catalog.<, OPERATOR 2 pg_catalog.<=, OPERATOR 3 pg_catalog.=, OPERATOR 4 pg_catalog.>=, OPERATOR 5 pg_catalog.>,
		    FUNCTION 1 pg_catalog.btint4cmp(integer, integer);
		CREATE OPERATOR FAMILY %[1]s.loose_ops USING hash;`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)

	objects, err := schemadiff.ListUnmodeledObjects(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.UnmodeledObject{
		{Kind: schemadiff.UnmodeledOperatorClass, Name: "int4_plain_ops using btree"},
		{Kind: schemadiff.UnmodeledOperatorFamily, Name: "loose_ops using hash"},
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

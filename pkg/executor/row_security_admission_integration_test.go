package executor_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

func requireRLSShapeRefusal(t *testing.T, pool *pgxpool.Pool, schema string, cause error) {
	t.Helper()
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	report, err := applyRLS(t, pool, schema, `CREATE TABLE documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents DISABLE ROW LEVEL SECURITY;`)
	require.ErrorIs(t, err, cause)
	assert.Equal(t, executor.CodeRowSecurityRefused, executor.OutcomeCode(err))
	assert.True(t, executor.OutcomeCode(err).Permanent())
	assert.Empty(t, report.Statements)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestExecuteRowSecurityRefusesReferencedTable(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.references_documents (
     document_id bigint REFERENCES %s.documents(id)
 );`, schema, schema))
	require.NoError(t, err)
	requireRLSShapeRefusal(t, pool, schema, schemadiff.ErrUnrenderableForeignKey)
}

func TestExecuteRowSecurityRefusesInheritanceParent(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.child_documents () INHERITS (%s.documents);`, schema, schema))
	require.NoError(t, err)
	requireRLSShapeRefusal(t, pool, schema, schemadiff.ErrUnrenderableInheritance)
}

func TestExecuteRowSecurityRefusesInheritanceChild(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.parent_documents (
     id bigint NOT NULL,
     owner_id bigint NOT NULL
 );
 ALTER TABLE %s.documents INHERIT %s.parent_documents;`, schema, schema, schema))
	require.NoError(t, err)
	requireRLSShapeRefusal(t, pool, schema, schemadiff.ErrUnrenderableInheritance)
}

func TestExecuteRowSecurityRefusesUnloggedTable(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.documents SET UNLOGGED;`, schema))
	require.NoError(t, err)
	requireRLSShapeRefusal(t, pool, schema, schemadiff.ErrUnrenderableUnlogged)
}

func TestExecuteRowSecurityRefusesPartitionedParent(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %s.documents;
 CREATE TABLE %s.documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 ) PARTITION BY RANGE (id);
 ALTER TABLE %s.documents ENABLE ROW LEVEL SECURITY;`, schema, schema, schema))
	require.NoError(t, err)
	requireRLSShapeRefusal(t, pool, schema, schemadiff.ErrUnrenderablePartitionedRowSecurity)
}

func TestExecuteRowSecurityRefusesNonOwnerBeforeLock(t *testing.T) {
	pool, schema := rlsFixture(t)
	role := pgx.Identifier{schema + "_writer"}.Sanitize()
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE ROLE %s;
 GRANT USAGE ON SCHEMA %s TO %s;
 GRANT UPDATE ON %s.documents TO %s;`, role, schema, role, schema, role))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+role+"; DROP ROLE "+role)
		require.NoError(t, err)
	})
	cfg := pool.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+role)
		return err
	}
	restricted, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer restricted.Close()
	// A conflicting lock makes the assertion distinguish early owner refusal
	// from an attempt that first waits for ACCESS EXCLUSIVE and times out.
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{schema, "documents"}.Sanitize()+" IN ACCESS SHARE MODE")
	require.NoError(t, err)
	_, err = applyRLS(t, restricted, schema, `CREATE TABLE documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents DISABLE ROW LEVEL SECURITY;`)
	require.ErrorIs(t, err, executor.ErrRowSecurityRefused)
	assert.Equal(t, executor.CodeRowSecurityRefused, executor.OutcomeCode(err))
	assert.True(t, executor.OutcomeCode(err).Permanent())
}

func TestExecuteRowSecurityAcceptsInheritedOwnership(t *testing.T) {
	pool, schema := rlsFixture(t)
	owner := pgx.Identifier{schema + "_owner"}.Sanitize()
	role := pgx.Identifier{schema + "_engine"}.Sanitize()
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_database()").Scan(&database))
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE ROLE %s;
 CREATE ROLE %s INHERIT;
 GRANT %s TO %s;
 GRANT USAGE ON SCHEMA %s TO %s;
 GRANT CREATE ON DATABASE %s TO %s;
 ALTER TABLE %s.documents OWNER TO %s;`, owner, role, owner, role, schema, role, pgx.Identifier{database}.Sanitize(), role, schema, owner))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+role+"; DROP OWNED BY "+owner+" CASCADE; DROP ROLE "+role+"; DROP ROLE "+owner)
		require.NoError(t, err)
	})
	cfg := pool.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+role)
		return err
	}
	engine, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer engine.Close()
	_, err = applyRLS(t, engine, schema, `CREATE TABLE documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents DISABLE ROW LEVEL SECURITY;`)
	require.NoError(t, err)
	actual, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.False(t, actual.RowSecurity.Enabled)
	assert.Empty(t, actual.RowSecurity.Policies)
}

// A policy change builds nothing from the table's rendering, so TOAST
// parameters beside a dropped column, which export refuses to write, do
// not stop a row-security apply whose file declares the live WITH clause.
// That holds whether a remaining text column guarantees a rebuilt table its
// TOAST table or only wide bounded columns, which export cannot rely on, do.
func TestExecuteRowSecurityAcceptsToastParametersBesideADroppedColumn(t *testing.T) {
	for _, tc := range []struct{ name, columns string }{
		{"a remaining text column", "body text"},
		{"only bounded columns", "title varchar(3000), summary varchar(3000)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, schema := rlsFixture(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %[1]s.documents;
 CREATE TABLE %[1]s.documents (id bigint PRIMARY KEY, owner_id bigint NOT NULL, %[2]s, legacy text)
     WITH (toast.autovacuum_enabled = false);
 ALTER TABLE %[1]s.documents DROP COLUMN legacy;
 ALTER TABLE %[1]s.documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON %[1]s.documents FOR SELECT USING (owner_id = 7);`, schema, tc.columns))
			require.NoError(t, err)

			_, err = applyRLS(t, pool, schema, fmt.Sprintf(`CREATE TABLE documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL,
     %s
 ) WITH (toast.autovacuum_enabled = false);
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 9);`, tc.columns))
			require.NoError(t, err)
			var qual string
			require.NoError(t, pool.QueryRow(t.Context(),
				"SELECT pg_get_expr(polqual, polrelid) FROM pg_policy WHERE polrelid = $1::regclass AND polname = 'readers'",
				schema+".documents").Scan(&qual))
			assert.Equal(t, "(owner_id = 9)", qual)
		})
	}
}

// A serial whose sequence is tuned away from its defaults is something only
// export refuses: the serial shorthand cannot state the declaration, but a
// policy change builds nothing from the table's rendering, so the apply
// goes ahead.
func TestExecuteRowSecurityAcceptsADeclaredSerialSequence(t *testing.T) {
	for _, tc := range []struct{ name, setup string }{
		{"a tuned serial", `CREATE TABLE %[1]s.documents (id bigserial PRIMARY KEY, owner_id bigint NOT NULL);
 ALTER SEQUENCE %[1]s.documents_id_seq MAXVALUE 5000 CACHE 10;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, schema := rlsFixture(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %[1]s.documents;
 `+tc.setup+`
 ALTER TABLE %[1]s.documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON %[1]s.documents FOR SELECT USING (owner_id = 7);`, schema))
			require.NoError(t, err)
			live, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
			require.NoError(t, err)
			require.NotNil(t, live.Columns[0].Sequence, "the fixture's serial must carry a declaration")

			_, err = applyRLS(t, pool, schema, `CREATE TABLE documents (
     id bigserial PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 9);`)
			require.NoError(t, err)
			var qual string
			require.NoError(t, pool.QueryRow(t.Context(),
				"SELECT pg_get_expr(polqual, polrelid) FROM pg_policy WHERE polrelid = $1::regclass AND polname = 'readers'",
				schema+".documents").Scan(&qual))
			assert.Equal(t, "(owner_id = 9)", qual)
		})
	}
}

// A column whose default draws from a sequence the table does not own, one
// that several tables share or one a renamed table kept, renders as the
// server prints it, naming the live sequence. A policy change on such a
// table goes ahead and leaves the sequence as it was.
func TestExecuteRowSecurityAcceptsADefaultOnASequenceItDoesNotOwn(t *testing.T) {
	for _, tc := range []struct{ name, setup, column, sequence string }{
		{"a shared sequence", `CREATE SEQUENCE %[1]s.doc_ids;
 CREATE TABLE %[1]s.documents (id bigint NOT NULL DEFAULT nextval('%[1]s.doc_ids'), owner_id bigint NOT NULL);`,
			"id bigint DEFAULT nextval('doc_ids'::regclass) NOT NULL", "doc_ids"},
		{"a renamed serial table", `CREATE TABLE %[1]s.orders_old (id bigserial, owner_id bigint NOT NULL);
 ALTER TABLE %[1]s.orders_old RENAME TO documents;`,
			"id bigint DEFAULT nextval('orders_old_id_seq'::regclass) NOT NULL", "orders_old_id_seq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, schema := rlsFixture(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %[1]s.documents;
 `+tc.setup+`
 ALTER TABLE %[1]s.documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON %[1]s.documents FOR SELECT USING (owner_id = 7);`, schema))
			require.NoError(t, err)

			_, err = applyRLS(t, pool, schema, `CREATE TABLE documents (
     `+tc.column+`,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 9);`)
			require.NoError(t, err)
			var qual string
			require.NoError(t, pool.QueryRow(t.Context(),
				"SELECT pg_get_expr(polqual, polrelid) FROM pg_policy WHERE polrelid = $1::regclass AND polname = 'readers'",
				schema+".documents").Scan(&qual))
			assert.Equal(t, "(owner_id = 9)", qual)
			var sequences []string
			rows, err := pool.Query(t.Context(), "SELECT sequencename FROM pg_sequences WHERE schemaname = $1 ORDER BY 1", schema)
			require.NoError(t, err)
			sequences, err = pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			assert.Equal(t, []string{tc.sequence}, sequences, "the apply creates no sequence")
		})
	}
}

// A serial widened to bigint by hand keeps an integer sequence, which the
// file's bigserial does not declare, so the table differs from the file in
// a way no plan converges. A policy change on it is refused with nothing
// changed, naming the ALTER SEQUENCE that closes the gap.
func TestExecuteRowSecurityRefusesAWidenedSerialWithAnIntegerSequence(t *testing.T) {
	pool, schema := rlsFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %[1]s.documents;
 CREATE TABLE %[1]s.documents (id serial PRIMARY KEY, owner_id bigint NOT NULL);
 ALTER TABLE %[1]s.documents ALTER COLUMN id TYPE bigint;
 ALTER TABLE %[1]s.documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON %[1]s.documents FOR SELECT USING (owner_id = 7);`, schema))
	require.NoError(t, err)

	_, err = applyRLS(t, pool, schema, `CREATE TABLE documents (
     id bigserial PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 9);`)
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)
	assert.ErrorContains(t, err, "run ALTER SEQUENCE "+schema+".documents_id_seq AS bigint on the target first")
	var qual string
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT pg_get_expr(polqual, polrelid) FROM pg_policy WHERE polrelid = $1::regclass AND polname = 'readers'",
		schema+".documents").Scan(&qual))
	assert.Equal(t, "(owner_id = 7)", qual, "nothing changed")
}

// The atomic executor changes only row security. A file whose row security
// matches and whose table definition differs is refused with nothing
// changed, and the refusal names the path that runs the table change; a
// file that changes both is refused as a mixed change.
func TestExecuteRowSecurityNamesTheTablePathForATableOnlyChange(t *testing.T) {
	pool, schema := rlsFixture(t)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	file := func(policy string) string {
		return fmt.Sprintf(`CREATE TABLE documents (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL,
     title text
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (%s);`, policy)
	}

	_, err = applyRLS(t, pool, schema, file("owner_id = 7"))
	require.ErrorIs(t, err, executor.ErrRowSecurityRefused)
	require.ErrorIs(t, err, schemadiff.ErrOnlyTableDiffers)
	assert.ErrorContains(t, err, "run the table change with migrate.RunDesiredWithRowSecurity")

	_, err = applyRLS(t, pool, schema, file("owner_id = 8"))
	require.ErrorIs(t, err, executor.ErrRowSecurityRefused)
	assert.NotErrorIs(t, err, schemadiff.ErrOnlyTableDiffers)
	assert.ErrorContains(t, err, "mixed table and row security changes")

	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing changed")
}

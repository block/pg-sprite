package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// authUsers creates a schema holding a users table with one row, the way a
// hosted auth service keeps its users apart from the app's tables, and
// returns the schema's name.
func authUsers(t *testing.T, f createFixture) string {
	t.Helper()
	auth := f.schema + "_auth"
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE SCHEMA %[1]s;
		CREATE TABLE %[1]s.users (id uuid PRIMARY KEY, n int NOT NULL DEFAULT 0);
		INSERT INTO %[1]s.users (id) VALUES ('00000000-0000-0000-0000-000000000001')`, auth))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", auth))
		if err != nil {
			t.Logf("drop schema %s: %v", auth, err)
		}
	})
	return auth
}

func todosWithRowSecurity(t *testing.T, auth string) statement.DesiredWithRowSecurity {
	t.Helper()
	return desiredRowSecurity(t, fmt.Sprintf(`CREATE TABLE todos (
     id bigint PRIMARY KEY,
     user_id uuid NOT NULL REFERENCES %s.users (id) ON DELETE CASCADE,
     task text
 );
 ALTER TABLE todos ENABLE ROW LEVEL SECURITY;
 CREATE POLICY own_todos ON todos USING (user_id IS NOT NULL);`, auth))
}

// A table whose row security and foreign key into another schema are
// declared in one file is created with both by one run: the key holds and
// the policy is in place. Without that schema listed, the run is refused
// before it creates anything.
func TestExecuteDesiredRowSecurityCreatesATableWithAForeignKeyIntoAnotherSchema(t *testing.T) {
	f := newCreateFixture(t, "todos")
	auth := authUsers(t, f)
	d := todosWithRowSecurity(t, auth)

	_, err := executor.ExecuteDesiredRowSecurity(t.Context(), f.pool, f.schema, "", d, createWithRowSecurityBudget)
	require.ErrorIs(t, err, schemadiff.ErrForeignKeySchemaNotAllowed)
	assert.False(t, relationExists(t, f.pool, f.schema, "todos"))

	d = d.WithForeignKeySchemas(auth)
	report, err := executor.ExecuteDesiredRowSecurity(t.Context(), f.pool, f.schema, "", d, createWithRowSecurityBudget)
	require.NoError(t, err)
	assert.True(t, report.TableCreated)
	require.NotEmpty(t, report.Statements)
	assert.Contains(t, report.Statements[0], fmt.Sprintf("REFERENCES %s.users (id) ON DELETE CASCADE", auth))

	live, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "todos")
	require.NoError(t, err)
	assert.True(t, live.RowSecurity.Enabled)
	require.Len(t, live.RowSecurity.Policies, 1)
	assert.Equal(t, "own_todos", live.RowSecurity.Policies[0].Name)
	wanted, err := schemadiff.IntrospectDesiredWithRowSecurity(t.Context(), f.pool, f.schema, d)
	require.NoError(t, err)
	_, err = schemadiff.DiffWithRowSecurity(f.schema, live, wanted)
	require.NoError(t, err, "the created table must already match the desired file")

	_, err = f.pool.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.todos (id, user_id) VALUES (1, '00000000-0000-0000-0000-000000000002')", f.schema))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23503", pgErr.Code, "a row whose user does not exist breaks the key")
}

// A write transaction left open on the referenced table outlasts the wait,
// so the create ends naming the writer without requesting the lock that
// would queue the table's other writers behind it, and nothing is created.
func TestExecuteDesiredRowSecurityEndsWhenAWriterOnTheReferencedTableOutlastsTheWait(t *testing.T) {
	f := newCreateFixture(t, "todos")
	auth := authUsers(t, f)
	d := todosWithRowSecurity(t, auth).WithForeignKeySchemas(auth)
	writer, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := writer.Rollback(context.WithoutCancel(t.Context())); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Logf("roll back writer: %v", err)
		}
	})
	_, err = writer.Exec(t.Context(), fmt.Sprintf("UPDATE %s.users SET n = n + 1", auth))
	require.NoError(t, err)
	var writerPID int32
	require.NoError(t, writer.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&writerPID))

	budget := executor.Budget{LockTimeout: time.Second, StatementTimeout: 2 * time.Second}
	_, err = executor.ExecuteDesiredRowSecurity(t.Context(), f.pool, f.schema, "", d, budget)

	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	assert.Equal(t, uint32(writerPID), holderErr.PID)
	assert.Equal(t, auth+".users", holderErr.Table)
	assert.False(t, relationExists(t, f.pool, f.schema, "todos"))
}

// An existing table with a foreign key has its row security changed like
// any other: the key is part of the table's shape, not a reason to refuse it.
func TestExecuteDesiredRowSecurityChangesThePoliciesOfATableWithAForeignKey(t *testing.T) {
	f := newCreateFixture(t, "todos")
	auth := authUsers(t, f)
	_, err := executor.ExecuteDesiredRowSecurity(t.Context(), f.pool, f.schema, "", todosWithRowSecurity(t, auth).WithForeignKeySchemas(auth), createWithRowSecurityBudget)
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "todos")
	require.NoError(t, err)
	require.NoError(t, executor.RowSecurityTableShapeRefusal(live))

	changed := desiredRowSecurity(t, fmt.Sprintf(`CREATE TABLE todos (
     id bigint PRIMARY KEY,
     user_id uuid NOT NULL REFERENCES %s.users (id) ON DELETE CASCADE,
     task text
 );
 ALTER TABLE todos ENABLE ROW LEVEL SECURITY;
 CREATE POLICY own_todos ON todos USING (user_id IS NOT NULL AND task IS NOT NULL);`, auth)).WithForeignKeySchemas(auth)
	report, err := executor.ExecuteDesiredRowSecurity(t.Context(), f.pool, f.schema, "", changed, createWithRowSecurityBudget)
	require.NoError(t, err)
	assert.False(t, report.TableCreated)
	live, err = schemadiff.Introspect(t.Context(), f.pool, f.schema, "todos")
	require.NoError(t, err)
	require.Len(t, live.RowSecurity.Policies, 1)
	require.NotNil(t, live.RowSecurity.Policies[0].Using)
	assert.Contains(t, *live.RowSecurity.Policies[0].Using, "task IS NOT NULL")
}

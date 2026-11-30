package migrate_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Enum-typed columns are ordinary columns to the desired-state path: the
// desired file names the enum unqualified, introspection renders the live
// column through format_type, and the two compare equal, so each change
// below plans exactly one native statement and a second run plans nothing.
// The enum itself is not desired-state content; it already exists in the
// target schema.

// enumDesiredFixture creates the account_state enum in a fresh schema, then
// the live table when liveTable is not empty.
func enumDesiredFixture(t *testing.T, pool *pgxpool.Pool, liveTable string) string {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TYPE %s.account_state AS ENUM ('open', 'closed')`, schema))
	require.NoError(t, err)
	if liveTable != "" {
		_, err = pool.Exec(t.Context(), fmt.Sprintf(liveTable, schema))
		require.NoError(t, err)
	}
	return schema
}

// convergeEnumDesired runs the desired file, asserts it executed exactly
// wantSQL natively, and asserts a second run finds nothing left to do.
func convergeEnumDesired(t *testing.T, pool *pgxpool.Pool, schema, desiredSQL, wantSQL string) {
	t.Helper()
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Plan.Statements, 1)
	assert.Equal(t, fmt.Sprintf(wantSQL, schema), res.Plan.Statements[0].SQL)

	again, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
	assert.Empty(t, again.Plan.Statements, "the enum column already matches the desired file")
}

func enumPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// Adding a NOT NULL enum column with a constant default is a catalog-only
// change: PostgreSQL stores the default instead of rewriting the table.
func TestRunDesiredAddsAnEnumColumnWithADefault(t *testing.T) {
	pool := enumPool(t)
	schema := enumDesiredFixture(t, pool, `
		CREATE TABLE %s.accounts (
			id bigint PRIMARY KEY
		)`)

	convergeEnumDesired(t, pool, schema, `
		CREATE TABLE accounts (
			id    bigint PRIMARY KEY,
			state account_state NOT NULL DEFAULT 'open'
		);`,
		`ALTER TABLE %s.accounts ADD COLUMN state account_state DEFAULT ('open'::account_state) NOT NULL`)

	var state string
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		WHERE attrelid = '%s.accounts'::regclass AND attname = 'state'`, schema)).Scan(&state))
	// The test session's search_path omits the fixture schema, so
	// format_type qualifies the name: the column is bound to that schema's enum.
	assert.Equal(t, schema+".account_state", state)
}

// A desired file can name an enum that lives in public, not in the table's
// schema: the scratch build and introspection both resolve the bare name
// through public, so the column binds to public's enum and the rerun is
// empty. The enum's name carries the fixture schema's so concurrent runs on
// a shared server do not collide in public.
func TestRunDesiredAddsAColumnOfAnEnumInPublic(t *testing.T) {
	pool := enumPool(t)
	schema := enumDesiredFixture(t, pool, `
		CREATE TABLE %s.accounts (
			id bigint PRIMARY KEY
		)`)
	enum := schema + "_tier"
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TYPE public.%s AS ENUM ('basic', 'premium')`, enum))
	require.NoError(t, err)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP TYPE IF EXISTS public.%s`, enum)); err != nil {
			t.Logf("drop public enum %s: %v", enum, err)
		}
	})

	convergeEnumDesired(t, pool, schema, fmt.Sprintf(`
		CREATE TABLE accounts (
			id   bigint PRIMARY KEY,
			tier %[1]s NOT NULL DEFAULT 'basic'
		);`, enum),
		`ALTER TABLE %s.accounts ADD COLUMN tier `+enum+` DEFAULT ('basic'::`+enum+`) NOT NULL`)

	var typeSchema string
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT n.nspname FROM pg_attribute a
		JOIN pg_type ty ON ty.oid = a.atttypid
		JOIN pg_namespace n ON n.oid = ty.typnamespace
		WHERE a.attrelid = '%s.accounts'::regclass AND a.attname = 'tier'`, schema)).Scan(&typeSchema))
	assert.Equal(t, "public", typeSchema, "the column is bound to the enum in public")
}

// An index on an enum column is planned like any other column index.
func TestRunDesiredIndexesAnEnumColumn(t *testing.T) {
	pool := enumPool(t)
	schema := enumDesiredFixture(t, pool, `
		CREATE TABLE %[1]s.accounts (
			id    bigint PRIMARY KEY,
			state %[1]s.account_state NOT NULL
		)`)

	convergeEnumDesired(t, pool, schema, `
		CREATE TABLE accounts (
			id    bigint PRIMARY KEY,
			state account_state NOT NULL
		);
		CREATE INDEX accounts_state_idx ON accounts (state);`,
		`CREATE INDEX accounts_state_idx ON %s.accounts USING btree (state)`)
}

// Changing an enum column's default renders the new default cast to the
// enum, the form introspection reads back, so the rerun is empty.
func TestRunDesiredChangesAnEnumColumnDefault(t *testing.T) {
	pool := enumPool(t)
	schema := enumDesiredFixture(t, pool, `
		CREATE TABLE %[1]s.accounts (
			id    bigint PRIMARY KEY,
			state %[1]s.account_state NOT NULL DEFAULT 'open'
		)`)

	convergeEnumDesired(t, pool, schema, `
		CREATE TABLE accounts (
			id    bigint PRIMARY KEY,
			state account_state NOT NULL DEFAULT 'closed'
		);`,
		`ALTER TABLE %s.accounts ALTER COLUMN state SET DEFAULT 'closed'::account_state`)
}

// A table that does not exist yet is created with its enum column as
// written; the greenfield create resolves the enum in the target schema.
func TestRunDesiredCreatesATableWithAnEnumColumn(t *testing.T) {
	pool := enumPool(t)
	schema := enumDesiredFixture(t, pool, "")

	convergeEnumDesired(t, pool, schema, `
		CREATE TABLE accounts (
			id    bigint PRIMARY KEY,
			state account_state NOT NULL DEFAULT 'open'
		);`,
		`CREATE TABLE %s.accounts (id bigint PRIMARY KEY, state account_state NOT NULL DEFAULT 'open')`)
}

// A change that adds an enum type and a column of it, run before the type
// exists, is refused at plan time with nothing executed: the table's plan
// builds the desired table on the server, which rejects the unknown type,
// so neither a new table nor a live one is touched. Once the enum type's own
// file has created the type, the same table files plan and run.
func TestRunDesiredRefusesAColumnOfAnEnumTheSchemaLacks(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.accounts (id bigint PRIMARY KEY)`, schema))
	require.NoError(t, err)
	live := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
		`CREATE TABLE accounts (id bigint PRIMARY KEY, state account_state);`)}
	fresh := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
		`CREATE TABLE ledgers (id bigint PRIMARY KEY, state account_state NOT NULL);`)}

	for name, req := range map[string]migrate.DesiredRequest{"live table": live, "new table": fresh} {
		t.Run(name+" before the type exists", func(t *testing.T) {
			res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, res.Outcome, "%s: %s", res.Reason, res.Detail)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
			assert.Contains(t, res.Detail, `type "account_state" does not exist`)
			assert.Contains(t, res.Detail, "nothing was planned or executed")
		})
	}
	assert.Equal(t, []string{"id"}, tableColumns(t, pool, schema, "accounts"), "the live table is untouched")
	assert.False(t, tableExists(t, pool, schema, "ledgers"), "the new table was not created")

	created, err := migrate.RunDesiredEnumType(t.Context(), pool, migrate.EnumTypeRequest{Schema: schema,
		Desired: parseEnumType(t, `CREATE TYPE account_state AS ENUM ('open', 'closed');`)}, runOptions())
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, created.Outcome, "%s: %s", created.Reason, created.Detail)

	for name, req := range map[string]migrate.DesiredRequest{"live table": live, "new table": fresh} {
		t.Run(name+" after the type exists", func(t *testing.T) {
			res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
			assert.Len(t, res.Plan.Statements, 1)
		})
	}
	assert.Equal(t, []string{"id", "state"}, tableColumns(t, pool, schema, "accounts"))
	assert.Equal(t, []string{"id", "state"}, tableColumns(t, pool, schema, "ledgers"))
}

// tableColumns lists the named table's columns in ordinal order.
func tableColumns(t *testing.T, pool *pgxpool.Pool, schema, table string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(),
		`SELECT column_name FROM information_schema.columns
		  WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position`, schema, table)
	require.NoError(t, err)
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		require.NoError(t, rows.Scan(&c))
		cols = append(cols, c)
	}
	require.NoError(t, rows.Err())
	return cols
}

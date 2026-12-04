package migrate_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// runOptions is a runnable policy for direct [migrate.Run] calls: the
// sanctioned embedding starting point, with the long-phase bounds tightened
// the way a caller tunes them — here so a hung test fails in a minute, not
// thirty.
func runOptions() migrate.Options {
	opts := migrate.DefaultOptions()
	opts.Budget.Concurrent.Overall = time.Minute
	opts.Budget.Validate.Overall = time.Minute
	return opts
}

func parseOne(t *testing.T, sql string) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne(sql)
	require.NoError(t, err)
	return st
}

// Run is the library front door: these tests drive its top-level dispatch —
// gate, force acknowledgement, and each router disposition — directly,
// without the CLI adapter, so a non-CLI embedding caller has the same
// coverage the CLI's integration tests give the flag surface.
func TestRunDispatch(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{})})
	require.NoError(t, err)
	defer pool.Close()

	t.Run("executes an instant change to one verdict", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.Equal(t, schema+".t", v.Table)

		var typ string
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT data_type FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'age'`, schema).Scan(&typ))
		assert.Equal(t, "integer", typ)
	})

	t.Run("substitutes the safer native sequence", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.t SELECT g, 'x' FROM generate_series(1, 100) g", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.Len(t, v.ExecutedSQL, 4, "the four-step SET NOT NULL sequence must be reported")

		var notNull bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT attnotnull FROM pg_attribute
			 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&notNull))
		assert.True(t, notNull)
	})

	// An unnamed CHECK runs as the same NOT VALID → VALIDATE sequence as a
	// named one, under the name the server would have chosen, and ends
	// validated.
	t.Run("names an unnamed check and validates it online", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, qty int)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.t SELECT g, g FROM generate_series(1, 100) g", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD CHECK (qty > 0)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.Equal(t, []string{
			fmt.Sprintf("ALTER TABLE %s.t ADD CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID", schema),
			fmt.Sprintf(`ALTER TABLE "%s"."t" VALIDATE CONSTRAINT "t_qty_check"`, schema),
		}, v.ExecutedSQL)

		var validated bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT convalidated FROM pg_constraint
			 WHERE conrelid = ($1 || '.t')::regclass AND conname = 't_qty_check'`, schema).Scan(&validated))
		assert.True(t, validated)
	})

	// When the table already holds the server's first choice, the unnamed
	// CHECK runs under the numbered name the server would move on to, so
	// the NOT VALID step does not collide with the existing constraint.
	t.Run("names an unnamed check past a name the table holds", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		for _, ddl := range []string{
			"CREATE TABLE %s.t (id int PRIMARY KEY, qty int)",
			"ALTER TABLE %s.t ADD CONSTRAINT t_qty_check CHECK (qty < 1000)",
		} {
			_, err := pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
			require.NoError(t, err, ddl)
		}

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD CHECK (qty > 0)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.Equal(t, []string{
			fmt.Sprintf("ALTER TABLE %s.t ADD CONSTRAINT t_qty_check1 CHECK (qty > 0) NOT VALID", schema),
			fmt.Sprintf(`ALTER TABLE "%s"."t" VALIDATE CONSTRAINT "t_qty_check1"`, schema),
		}, v.ExecutedSQL)
	})

	t.Run("re-checks the gate for callers that skipped it", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("DROP TABLE %s.t", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT to_regclass($1 || '.t') IS NOT NULL", schema).Scan(&exists))
		assert.True(t, exists, "a gated statement must never execute")
	})

	t.Run("refuses a copy-and-swap route the engine does not carry as backend-unavailable", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.t SELECT g, 'x' FROM generate_series(1, 100) g", schema))
		require.NoError(t, err)

		// A volatile default is evaluated per row at rewrite time; the
		// shadow-table engine has no carrying path for it yet.
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN joined timestamptz DEFAULT clock_timestamp()", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)

		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'joined'`, schema).Scan(&n))
		assert.Equal(t, 0, n, "the refused change must not touch the schema")
	})

	t.Run("carries a type rewrite's native siblings through copy-and-swap", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %s.t (
				id  int PRIMARY KEY,
				qty int,
				v   text
			)`, schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.t SELECT g, g, 'x' FROM generate_series(1, 100) g", schema))
		require.NoError(t, err)

		// The retype routes the statement to copy-and-swap; the SET NOT
		// NULL and the CHECK are native siblings that ride along inside the
		// gated ALTER on the shadow, so the swapped-in table carries all
		// three and every row.
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf(`
				ALTER TABLE %s.t
					ALTER COLUMN id TYPE bigint,
					ALTER COLUMN v SET NOT NULL,
					ADD CONSTRAINT t_qty_positive CHECK (qty > 0)`, schema)), copySwapRunOptions(url, schema+".t"))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)

		var idType string
		var vNotNull bool
		var checks, rows, qtySum int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT data_type FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&idType))
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT attnotnull FROM pg_attribute
			 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&vNotNull))
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_constraint
			 WHERE conrelid = ($1 || '.t')::regclass AND conname = 't_qty_positive' AND convalidated`, schema).Scan(&checks))
		require.NoError(t, pool.QueryRow(t.Context(),
			fmt.Sprintf("SELECT count(*), sum(qty) FROM %s.t", schema)).Scan(&rows, &qtySum))
		assert.Equal(t, "bigint", idType, "the retype is live under the source's name")
		assert.True(t, vNotNull, "the SET NOT NULL sibling rode along")
		assert.Equal(t, 1, checks, "the CHECK sibling rode along and is validated")
		assert.Equal(t, 100, rows, "every row is carried across the swap")
		assert.Equal(t, 5050, qtySum, "the carried rows keep their values")
	})

	t.Run("builds a key with storage parameters online and keeps them", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, email text)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
			"ALTER TABLE %s.t ADD CONSTRAINT k UNIQUE (email) WITH (fillfactor = 70)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		require.Len(t, v.ExecutedSQL, 2)
		assert.Contains(t, v.ExecutedSQL[0], "CREATE UNIQUE INDEX CONCURRENTLY")

		var def string
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT pg_get_indexdef(conindid) FROM pg_constraint WHERE conrelid = $1::regclass AND conname = 'k'",
			schema+".t").Scan(&def))
		assert.Contains(t, def, "WITH (fillfactor='70')")
	})

	t.Run("fails a unique key over duplicate rows as a data fault at the index build", func(t *testing.T) {
		// The key is built online as CREATE UNIQUE INDEX CONCURRENTLY, which
		// the duplicate emails fail with 23505. The code names the rows, not
		// the invalid index the build leaves under the key's name: no
		// recovery of that index gets a rerun past the same rows.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.t (
				id    int PRIMARY KEY,
				email text
			);
			INSERT INTO %[1]s.t (id, email) VALUES
				(1, 'a@example.com'),
				(2, 'a@example.com')`, schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
			ALTER TABLE %s.t
				ADD CONSTRAINT k UNIQUE (email)`, schema)), runOptions())

		require.ErrorIs(t, err, executor.ErrBuildLeftInvalidIndex, "the leftover is still reported")
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Equal(t, "23505", v.SQLState)
		assert.Equal(t, 1, v.FailedStep, "the index build is the first of the two steps")
		assert.Empty(t, v.ExecutedSQL, "nothing committed before the build failed")
		var valid bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT indisvalid FROM pg_index WHERE indexrelid = $1::regclass",
			schema+".k").Scan(&valid))
		assert.False(t, valid, "the failed build's invalid index stays for the operator to drop")
	})

	t.Run("refuses a key whose storage parameter it cannot carry, naming the manual sequence", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, email text)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
			"ALTER TABLE %s.t ADD CONSTRAINT k UNIQUE (email) WITH (fillfactor = s.seventy)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)
		assert.Equal(t, suggest.GuidanceUniqueIndexThenConstraint, v.Guidance,
			"the statement already is one operation, so the manual path builds the key, not a split")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = $1::regclass AND conname = 'k')",
			schema+".t").Scan(&exists))
		assert.False(t, exists, "the refused change must not touch the schema")
	})

	t.Run("refuses an unconstructible rewrite as rewrite-required", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN nickname text UNIQUE", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)
		assert.Equal(t, suggest.GuidanceAddColumnThenConstraint, v.Guidance)

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'nickname')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused change must not touch the schema")
	})

	t.Run("refuses an app-breaking rename as rewrite-required", func(t *testing.T) {
		// RENAME COLUMN is a brief catalog change for PostgreSQL, but every
		// application instance still reading the old name fails the moment
		// it commits. Without an override the verdict refuses and names the
		// expand-and-contract path; the column keeps its name.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.users (id int PRIMARY KEY, name text)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.users RENAME COLUMN name TO full_name", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)
		assert.Equal(t, verdict.ClassByDesign, v.Class, "no SQL exists to substitute, so the refusal is by design, not a missing capability")
		assert.Equal(t, suggest.GuidanceExpandContractColumn, v.Guidance)
		assert.False(t, v.Forced)

		assert.True(t, columnExists(t, pool, schema, "users", "name"), "the refused rename must not touch the schema")
		assert.False(t, columnExists(t, pool, schema, "users", "full_name"))
	})

	t.Run("refuses a table rename, and runs it only when the override names the table as it is now", func(t *testing.T) {
		// RENAME TO breaks every instance still querying the old table name.
		// Unforced, it is refused by design with the coordinated-rename
		// guidance. The override must name the table as it exists before
		// the rename: naming the new name is a mismatch and runs nothing.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %s.users (
				id int PRIMARY KEY
			)`, schema))
		require.NoError(t, err)
		rename := fmt.Sprintf("ALTER TABLE %s.users RENAME TO accounts", schema)

		v, err := migrate.Run(t.Context(), pool, parseOne(t, rename), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)
		assert.Equal(t, verdict.ClassByDesign, v.Class)
		assert.Equal(t, suggest.GuidanceCoordinatedTableRename, v.Guidance)

		opts := runOptions()
		opts.Force = schema + ".accounts"
		_, err = migrate.Run(t.Context(), pool, parseOne(t, rename), opts)
		require.Error(t, err, "the acknowledgement names the new name, not the table as it exists now")
		assert.True(t, tableExists(t, pool, schema, "users"))
		assert.False(t, tableExists(t, pool, schema, "accounts"))

		opts.Force = schema + ".users"
		v, err = migrate.Run(t.Context(), pool, parseOne(t, rename), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.True(t, v.Forced)
		assert.False(t, tableExists(t, pool, schema, "users"))
		assert.True(t, tableExists(t, pool, schema, "accounts"))
	})

	t.Run("refuses a forced rename on a table above the size threshold", func(t *testing.T) {
		// The override does not lift the size guard: on a table above
		// MaxTableSizeBytes the forced rename is refused as table-too-large
		// and nothing runs. The threshold is lowered so a small table is
		// over it.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %s.users (
				id   int PRIMARY KEY,
				name text
			)`, schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(`
			INSERT INTO %s.users
			SELECT g, repeat('x', 500)
			FROM generate_series(1, 5000) g`, schema))
		require.NoError(t, err)

		opts := runOptions()
		opts.MaxTableSizeBytes = 1024
		opts.Force = schema + ".users"
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.users RENAME COLUMN name TO full_name", schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonTableTooLarge, v.Reason)
		assert.True(t, v.Forced)
		assert.True(t, columnExists(t, pool, schema, "users", "name"), "the refused rename must not touch the schema")
	})

	t.Run("runs the acknowledged rename as-is", func(t *testing.T) {
		// The override names the table, so the operator has accepted the
		// application break; the rename then runs as the brief catalog
		// change it is.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.users (id int PRIMARY KEY, name text)", schema))
		require.NoError(t, err)

		opts := runOptions()
		opts.Force = schema + ".users"
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.users RENAME COLUMN name TO full_name", schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.True(t, v.Forced, "the verdict must record the override")
		assert.Empty(t, v.ExecutedSQL, "the submitted form ran as-is; no substitution to report")

		assert.False(t, columnExists(t, pool, schema, "users", "name"))
		assert.True(t, columnExists(t, pool, schema, "users", "full_name"))
	})

	t.Run("runs the acknowledged submitted form as-is", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.t SELECT g, 'x' FROM generate_series(1, 100) g", schema))
		require.NoError(t, err)

		opts := runOptions()
		opts.Force = schema + ".t"
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema)), opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.True(t, v.Forced, "the verdict must record the override")
		assert.Empty(t, v.ExecutedSQL, "the submitted form ran as-is; no substitution to report")

		var notNull bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT attnotnull FROM pg_attribute
			 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&notNull))
		assert.True(t, notNull)
	})

	t.Run("returns the failed verdict together with the operational error", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
		require.NoError(t, err)
		// The NULL row makes the substituted sequence's VALIDATE CONSTRAINT
		// step fail after the scaffold CHECK ... NOT VALID has committed.
		_, err = pool.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.t VALUES (1, NULL)", schema))
		require.NoError(t, err)

		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema)), runOptions())
		require.Error(t, err, "an execution failure is an operational error")
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome,
			"the failed verdict is the error's machine-readable twin — both return together")
		assert.Equal(t, string(executor.CodeDataFault), v.Code, "the null row fails the validation on every rerun")
		assert.Len(t, v.ExecutedSQL, 1, "exactly the scaffold step committed before the failure")

		var scaffolds int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_constraint con
			   JOIN pg_class c ON c.oid = con.conrelid
			   JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = $1 AND c.relname = 't' AND con.contype = 'c'`, schema).Scan(&scaffolds))
		assert.Equal(t, 1, scaffolds, "the committed prefix must describe real surviving state")
	})

	t.Run("rejects a mismatched force acknowledgement before a verdict", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		opts := runOptions()
		opts.Force = schema + ".wrong"
		v, err := migrate.Run(t.Context(), pool,
			parseOne(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema)), opts)
		require.Error(t, err)
		assert.Equal(t, verdict.Verdict{}, v, "an error before a verdict carries a zero verdict")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'age')`, schema).Scan(&exists))
		assert.False(t, exists, "nothing may execute on an acknowledgement mismatch")
	})
}

package migrate_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// columnType is the column's live type as format_type renders it.
func columnType(t *testing.T, pool *pgxpool.Pool, schema, table, column string) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_catalog.format_type(a.atttypid, a.atttypmod)
		   FROM pg_catalog.pg_attribute a
		  WHERE a.attrelid = pg_catalog.to_regclass(pg_catalog.quote_ident($1) || '.' || pg_catalog.quote_ident($2))
		    AND a.attname = $3 AND NOT a.attisdropped`,
		schema, table, column).Scan(&typ))
	return typ
}

// A column a view or materialized view reads cannot be retyped or dropped
// while the view exists; PostgreSQL refuses even a type change it would
// otherwise relabel without a rewrite, and one that needs a rewrite is
// refused before the copy-and-swap route runs. The run is refused at plan
// time with each view named by its kind and the manual path the change
// takes with the views out of the way, so the operator learns what to
// change before anything reaches the server, and the column is left as it
// was. A rename, which the
// views follow, is not a dependent-view refusal — it runs once the override
// names the table — and changes to a column no view reads still run.
func TestRunRefusesChangingAColumnAViewReads(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	seed := func(t *testing.T) string {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.users (id bigint PRIMARY KEY, email varchar(50), note text);
			CREATE VIEW %[1]s.active_users AS SELECT id, email FROM %[1]s.users;
			CREATE MATERIALIZED VIEW %[1]s."Mail Report" AS SELECT email FROM %[1]s.users`, schema))
		require.NoError(t, err)
		return schema
	}

	const recreate = "In one transaction, drop those views and materialized views, run the change, and recreate them. " +
		"Recreating a materialized view runs its query to fill it again while the transaction blocks the table"
	for _, tc := range []struct {
		name      string
		statement string
		help      string
	}{
		{name: "a type change the server would relabel", statement: "ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)", help: recreate},
		{name: "a type change to text", statement: "ALTER TABLE %s.users ALTER COLUMN email TYPE text", help: recreate},
		{
			name: "a type change copy-and-swap would run", statement: "ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(20)",
			help: "Add a column of the new type instead, have the application write to both and backfill it, point those views and materialized views at it and switch reads to it, then drop the old column once nothing uses it",
		},
		{
			name: "a column drop", statement: "ALTER TABLE %s.users DROP COLUMN email",
			help: "Change those views and materialized views so they no longer read the column, then re-plan the drop",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := seed(t)
			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(tc.statement, schema)), runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
			assert.Equal(t, []string{
				fmt.Sprintf(`"%s"."Mail Report"`, schema),
				fmt.Sprintf(`"%s"."active_users"`, schema),
			}, v.DependentViews)
			assert.Contains(t, v.Detail, fmt.Sprintf(`a column read by view "%s"."active_users" and materialized view "%s"."Mail Report"`, schema, schema))
			assert.Contains(t, v.Detail, tc.help)
			assert.Equal(t, "character varying(50)", columnType(t, pool, schema, "users", "email"))
		})
	}

	t.Run("the plan names the views", func(t *testing.T) {
		schema := seed(t)
		st := parseOne(t, fmt.Sprintf("ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)", schema))
		facts, err := migrate.LiveFacts(t.Context(), pool, st)
		require.NoError(t, err)
		plan, err := planner.Classify(st.SQL(), facts.Classifier)
		require.NoError(t, err)
		require.Len(t, plan.Decisions, 1)
		assert.Equal(t, planner.ReasonDependentView, plan.Decisions[0].Reason)
		assert.Equal(t, []string{
			fmt.Sprintf(`"%s"."Mail Report"`, schema),
			fmt.Sprintf(`"%s"."active_users"`, schema),
		}, plan.Decisions[0].DependentViews)
		assert.Equal(t, []string{fmt.Sprintf(`"%s"."Mail Report"`, schema)}, plan.Decisions[0].DependentMaterializedViews)
		assert.Equal(t, planner.DependentFixRecreateAroundChange, plan.Decisions[0].DependentFix)
	})

	// A view that reads one of the blocking views has to be dropped
	// before it, so the refusal gives the order to drop every view in and
	// warns what recreating a view loses, a materialized view's indexes
	// included.
	t.Run("the refusal names the views that read the views", func(t *testing.T) {
		schema := seed(t)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`CREATE VIEW %[1]s.mail_top AS SELECT email FROM %[1]s."Mail Report"`, schema))
		require.NoError(t, err)
		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Contains(t, v.Detail, fmt.Sprintf(`Drop the views in this order: view "%[1]s"."mail_top", then materialized view "%[1]s"."Mail Report", then view "%[1]s"."active_users", and recreate them in reverse`, schema))
		assert.Contains(t, v.Detail, "A dropped view loses its grants, comment, owner, options such as security_barrier, rules, INSTEAD OF triggers and column defaults, and a materialized view its indexes too")
	})

	for _, tc := range []struct {
		name      string
		statement string
		// forced acknowledges the rename, which migrate refuses by
		// default as app-breaking; the view gate is what this case proves
		// does not fire.
		forced bool
		// destructive acknowledges the dropped column's data loss, which
		// migrate refuses by default; the view gate is what this case
		// proves does not fire.
		destructive bool
		check       func(t *testing.T, schema string)
	}{
		{
			name:      "renaming the column the views read",
			statement: "ALTER TABLE %s.users RENAME COLUMN email TO mail",
			forced:    true,
			check: func(t *testing.T, schema string) {
				assert.True(t, columnExists(t, pool, schema, "users", "mail"))
			},
		},
		{
			name:        "dropping a column no view reads",
			statement:   "ALTER TABLE %s.users DROP COLUMN note",
			destructive: true,
			check: func(t *testing.T, schema string) {
				assert.False(t, columnExists(t, pool, schema, "users", "note"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := seed(t)
			opts := runOptions()
			if tc.forced {
				opts.Force = schema + ".users"
			}
			if tc.destructive {
				opts.AllowDestructive = schema + ".users"
			}
			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(tc.statement, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "detail: %s", v.Detail)
			assert.Empty(t, v.DependentViews)
			tc.check(t, schema)
		})
	}
}

// A recursive change reaches the column on every table below, so a view on
// an inheritance child refuses the parent's change with the child's view
// named, while the same drop under ONLY, which leaves the child's column in
// place, runs.
func TestRunRefusesChangingAColumnAChildsViewReads(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	seed := func(t *testing.T) string {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.users (id bigint PRIMARY KEY, email varchar(50));
			CREATE TABLE %[1]s.admins (level int) INHERITS (%[1]s.users);
			CREATE VIEW %[1]s.admin_mail AS SELECT email, level FROM %[1]s.admins`, schema))
		require.NoError(t, err)
		return schema
	}

	for _, statement := range []string{
		"ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)",
		"ALTER TABLE %s.users DROP COLUMN email",
	} {
		t.Run(statement, func(t *testing.T) {
			schema := seed(t)
			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(statement, schema)), runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, []string{fmt.Sprintf(`"%s"."admin_mail"`, schema)}, v.DependentViews)
			assert.Contains(t, v.Detail, fmt.Sprintf(`a column read by view "%s"."admin_mail"`, schema))
			assert.Equal(t, "character varying(50)", columnType(t, pool, schema, "admins", "email"))
		})
	}

	t.Run("dropping under ONLY", func(t *testing.T) {
		schema := seed(t)
		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("ALTER TABLE ONLY %s.users DROP COLUMN email", schema)), destructiveOptions(schema+".users"))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "detail: %s", v.Detail)
		assert.False(t, columnExists(t, pool, schema, "users", "email"))
		assert.True(t, columnExists(t, pool, schema, "admins", "email"))
	})
}

// A recursive drop leaves a child's copy of the column in place when the
// child declares the column itself, so a view on that copy does not block
// the drop and the run goes ahead: the parent loses the column, the child
// and its view keep theirs. A type change still reaches the child's copy,
// so the same view refuses it.
func TestRunDropsAColumnAChildDeclaresWhileAViewReadsTheChildsCopy(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	seed := func(t *testing.T) string {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.users (id bigint PRIMARY KEY, email varchar(50));
			CREATE TABLE %[1]s.admins (email varchar(50), level int) INHERITS (%[1]s.users);
			CREATE VIEW %[1]s.admin_mail AS SELECT email, level FROM %[1]s.admins`, schema))
		require.NoError(t, err)
		return schema
	}

	t.Run("the drop runs", func(t *testing.T) {
		schema := seed(t)
		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("ALTER TABLE %s.users DROP COLUMN email", schema)), destructiveOptions(schema+".users"))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "detail: %s", v.Detail)
		assert.False(t, columnExists(t, pool, schema, "users", "email"))
		assert.True(t, columnExists(t, pool, schema, "admins", "email"))
	})

	t.Run("a type change is refused", func(t *testing.T) {
		schema := seed(t)
		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)", schema)), runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, []string{fmt.Sprintf(`"%s"."admin_mail"`, schema)}, v.DependentViews)
		assert.Equal(t, "character varying(50)", columnType(t, pool, schema, "admins", "email"))
	})
}

// The views are read only for a statement that retypes or drops a column,
// the two changes they block; any other ALTER TABLE plans without that
// catalog read.
func TestLiveFactsReadsDependentViewsOnlyForARetypeOrDrop(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (id bigint PRIMARY KEY, email text);
		CREATE VIEW %[1]s.active_users AS SELECT id, email FROM %[1]s.users`, schema))
	require.NoError(t, err)
	want := []string{fmt.Sprintf(`"%s"."active_users"`, schema)}

	for _, sql := range []string{
		"ALTER TABLE %s.users ADD COLUMN note text",
		"ALTER TABLE %s.users ALTER COLUMN email SET NOT NULL",
		"ALTER TABLE %s.users RENAME COLUMN email TO mail",
	} {
		facts, err := migrate.LiveFacts(t.Context(), pool, parseOne(t, fmt.Sprintf(sql, schema)))
		require.NoError(t, err, sql)
		assert.Nil(t, facts.Classifier.DependentViews, sql)
		assert.Nil(t, facts.Classifier.DropDependentViews, sql)
		assert.Nil(t, facts.Classifier.OwnDependentViews, sql)
	}
	for _, sql := range []string{
		"ALTER TABLE %s.users ALTER COLUMN email TYPE varchar(100)",
		"ALTER TABLE %s.users ADD COLUMN note text, DROP COLUMN email",
	} {
		facts, err := migrate.LiveFacts(t.Context(), pool, parseOne(t, fmt.Sprintf(sql, schema)))
		require.NoError(t, err, sql)
		assert.Equal(t, want, facts.Classifier.DependentViews["email"], sql)
		assert.Equal(t, want, facts.Classifier.DropDependentViews["email"], sql)
		assert.Equal(t, want, facts.Classifier.OwnDependentViews["email"], sql)
	}
}

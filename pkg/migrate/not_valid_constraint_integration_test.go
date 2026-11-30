package migrate_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A desired check constraint is added online as NOT VALID and then
// validated. When a row violates it, the validation fails after the NOT
// VALID constraint committed, which leaves the live table carrying the
// declared constraint unvalidated. Once the operator fixes the row, the next
// run converges by validating that constraint: one non-destructive
// statement, no drop of the constraint the first run added, and a third run
// plans nothing.
func TestRunDesiredValidatesTheConstraintAFailedValidationLeftBehind(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	table := pgx.Identifier{schema, "t"}.Sanitize()
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s (id int PRIMARY KEY, qty int);
		INSERT INTO %[1]s VALUES (1, -1)`, table))
	require.NoError(t, err)

	req := migrate.DesiredRequest{
		Schema:  schema,
		Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty > 0))"),
	}
	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.Error(t, err, "the violating row fails the validation")
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Equal(t, []bool{false}, constraintValidity(t, pool, schema, "t_qty_check"),
		"the constraint committed NOT VALID before its validation failed")

	_, err = pool.Exec(t.Context(), fmt.Sprintf("UPDATE %s SET qty = 1", table))
	require.NoError(t, err)

	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	require.Len(t, res.Plan.Statements, 1)
	st := res.Plan.Statements[0]
	assert.Equal(t, schemadiff.ChangeValidateConstraint, st.Kind)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.t VALIDATE CONSTRAINT t_qty_check", schema), st.SQL)
	assert.False(t, st.Destructive)
	assert.Equal(t, &schemadiff.ConstraintValidation{Constraint: "t_qty_check", Def: "CHECK ((qty > 0)) NOT VALID"}, st.Validates,
		"the plan carries the definition execution checks again before validating")
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, verdict.OutcomeExecuted, res.Verdicts[0].Outcome)
	assert.Equal(t, []bool{true}, constraintValidity(t, pool, schema, "t_qty_check"),
		"the same constraint is validated, not dropped and re-added")

	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
}

// constraintValidity lists convalidated for every constraint of the name on
// schema.t, so a test sees both whether the constraint exists and whether
// the server has validated it.
func constraintValidity(t *testing.T, pool *pgxpool.Pool, schema, name string) []bool {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT c.convalidated FROM pg_constraint c
		WHERE c.conrelid = ($1 || '.t')::regclass AND c.conname = $2`,
		pgx.Identifier{schema}.Sanitize(), name)
	require.NoError(t, err)
	validity, err := pgx.CollectRows(rows, pgx.RowTo[bool])
	require.NoError(t, err)
	return validity
}

// A desired check constraint the file declares NOT VALID is added NOT VALID
// and left unvalidated, so rows that violate it stay and the run succeeds.
// The next run plans nothing, and still plans nothing once the constraint
// is validated by hand. Changing its definition while it stays declared NOT
// VALID plans a swap without a validation, and taking NOT VALID out of the
// file plans the one validation.
func TestRunDesiredKeepsAConstraintTheFileDeclaresNotValid(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	table := pgx.Identifier{schema, "t"}.Sanitize()
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s (id int PRIMARY KEY, qty int);
		INSERT INTO %[1]s VALUES (1, -1)`, table))
	require.NoError(t, err)
	run := func(file string) migrate.DesiredResult {
		t.Helper()
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, file)}, runOptions())
		require.NoError(t, err)
		return res
	}
	sqls := func(res migrate.DesiredResult) []string {
		var out []string
		for _, st := range res.Plan.Statements {
			out = append(out, st.SQL)
		}
		return out
	}

	res := run("CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID)")
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %s.t ADD CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID", schema)}, sqls(res))
	assert.Equal(t, []bool{false}, constraintValidity(t, pool, schema, "t_qty_check"), "the constraint stays unvalidated")

	assert.Empty(t, sqls(run("CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID)")),
		"the unvalidated constraint matches the file")

	res = run("CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty >= 0) NOT VALID)")
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %s.t DROP CONSTRAINT t_qty_check, ADD CONSTRAINT t_qty_check CHECK (qty >= 0) NOT VALID", schema)}, sqls(res),
		"a changed definition swaps without a validation")
	assert.True(t, res.Plan.Statements[0].Destructive)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		UPDATE %[1]s SET qty = 1;
		ALTER TABLE %[1]s VALIDATE CONSTRAINT t_qty_check`, table))
	require.NoError(t, err)
	assert.Empty(t, sqls(run("CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID)")),
		"a validated constraint still matches a file that declares it NOT VALID")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %[1]s DROP CONSTRAINT t_qty_check;
		ALTER TABLE %[1]s ADD CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID`, table))
	require.NoError(t, err)
	res = run("CREATE TABLE t (id int PRIMARY KEY, qty int, CONSTRAINT t_qty_check CHECK (qty > 0))")
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %s.t VALIDATE CONSTRAINT t_qty_check", schema)}, sqls(res),
		"a file without NOT VALID validates the constraint")
	assert.Equal(t, []bool{true}, constraintValidity(t, pool, schema, "t_qty_check"))
}

// A foreign key the file declares NOT VALID is added NOT VALID, bound to the
// live referenced table, and left unvalidated, so a row that breaks it stays
// and the run succeeds. The next run plans nothing. Changing its definition
// while it stays declared NOT VALID plans a swap without a validation.
func TestRunDesiredKeepsAForeignKeyTheFileDeclaresNotValid(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (id int PRIMARY KEY);
		CREATE TABLE %[1]s.t (id int PRIMARY KEY, user_id int);
		INSERT INTO %[1]s.t VALUES (1, 99)`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	run := func(file string) migrate.DesiredResult {
		t.Helper()
		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, file)}, runOptions())
		require.NoError(t, err)
		return res
	}
	sqls := func(res migrate.DesiredResult) []string {
		var out []string
		for _, st := range res.Plan.Statements {
			out = append(out, st.SQL)
		}
		return out
	}

	res := run("CREATE TABLE t (id int PRIMARY KEY, user_id int, CONSTRAINT t_user_fk FOREIGN KEY (user_id) REFERENCES users (id) NOT VALID)")
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %[1]s.t ADD CONSTRAINT t_user_fk FOREIGN KEY (user_id) REFERENCES %[1]s.users (id) NOT VALID", schema)}, sqls(res))
	assert.Equal(t, []bool{false}, constraintValidity(t, pool, schema, "t_user_fk"), "the key stays unvalidated")

	assert.Empty(t, sqls(run("CREATE TABLE t (id int PRIMARY KEY, user_id int, CONSTRAINT t_user_fk FOREIGN KEY (user_id) REFERENCES users (id) NOT VALID)")),
		"the unvalidated key matches the file")

	res = run("CREATE TABLE t (id int PRIMARY KEY, user_id int, CONSTRAINT t_user_fk FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE NOT VALID)")
	assert.Equal(t, []string{fmt.Sprintf("ALTER TABLE %[1]s.t DROP CONSTRAINT t_user_fk, ADD CONSTRAINT t_user_fk FOREIGN KEY (user_id) REFERENCES %[1]s.users (id) ON DELETE CASCADE NOT VALID", schema)}, sqls(res),
		"a changed definition swaps without a validation")
	assert.True(t, res.Plan.Statements[0].Destructive)
	assert.Equal(t, []bool{false}, constraintValidity(t, pool, schema, "t_user_fk"))
}

// PostgreSQL 18 adds a foreign key NOT VALID to a partitioned table; earlier
// servers refuse it. A partitioned desired table that declares one runs on
// 18, and before 18 the run is refused with the server's reason and runs
// nothing, instead of building a validated key the file did not declare.
func TestRunDesiredPartitionedForeignKeyNotValidFollowsTheServer(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.users (id int PRIMARY KEY)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version))

	file := "CREATE TABLE events (id int, user_id int, CONSTRAINT events_user_fk FOREIGN KEY (user_id) REFERENCES users (id) NOT VALID) PARTITION BY RANGE (id)"
	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, file)}, runOptions())
	require.NoError(t, err)
	if version >= 180000 {
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		require.NotEmpty(t, res.Plan.Statements)
		assert.Contains(t, res.Plan.Statements[0].SQL, "CREATE TABLE "+schema+".events")
		return
	}
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
	assert.Contains(t, res.Detail, `cannot add NOT VALID foreign key on partitioned table "events"`)
	assert.Empty(t, res.Verdicts, "nothing runs")
}

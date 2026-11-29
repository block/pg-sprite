package statement_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// Two-oracle check: each step below is refused by the server because of
// existing rows, and the finder StepRowCheck reads from the same step lists
// exactly the rows the server refused, no more and no fewer. Each case runs
// in its own schema.
func TestStepRowCheckFinderListsTheRowsTheServerRefuses(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// Under a case-insensitive collation "Ada" and "ada" are equal, so the
	// index refuses them; grouping under the same collation finds them,
	// where grouping the plain column would not.
	t.Run("unique index under a case-insensitive collation", func(t *testing.T) {
		schema := freshSchema(t, pool, "ci_key")
		exec(t, pool, fmt.Sprintf(`
			CREATE COLLATION %[1]s.case_insensitive (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
			CREATE TABLE %[1]s.orders (
				id bigint PRIMARY KEY,
				name text
			);
			INSERT INTO %[1]s.orders VALUES (1, 'Ada'), (2, 'ada'), (3, 'Bob'), (4, NULL), (5, NULL)`, schema))
		step := fmt.Sprintf(`CREATE UNIQUE INDEX orders_name_key ON %[1]s.orders (name COLLATE %[1]s.case_insensitive)`, schema)
		assertFinderMatchesRefusal(t, pool, schema, step, "", "23505", 1)
	})

	// A partial index on a constant allows one covered row: the two live
	// rows collide, the deleted one is not covered.
	t.Run("partial unique index on a constant", func(t *testing.T) {
		schema := freshSchema(t, pool, "const_key")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (
				id bigint PRIMARY KEY,
				deleted_at timestamptz
			);
			INSERT INTO %[1]s.orders VALUES (1, NULL), (2, NULL), (3, now())`, schema))
		step := fmt.Sprintf(`CREATE UNIQUE INDEX orders_one_live ON %[1]s.orders ((2)) WHERE deleted_at IS NULL`, schema)
		assertFinderMatchesRefusal(t, pool, schema, step, "", "23505", 1)
	})

	// MATCH FULL refuses (1, NULL) for being partly NULL and (5, 5) for its
	// missing parent; (1, 1) has a parent and (NULL, NULL) is checked
	// against none.
	t.Run("match full foreign key", func(t *testing.T) {
		schema := freshSchema(t, pool, "match_full")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.pairs (
				x int,
				y int,
				PRIMARY KEY (x, y)
			);
			CREATE TABLE %[1]s.orders (
				id bigint PRIMARY KEY,
				a int,
				b int
			);
			INSERT INTO %[1]s.pairs VALUES (1, 1);
			INSERT INTO %[1]s.orders VALUES (1, 1, NULL), (2, 5, 5), (3, 1, 1), (4, NULL, NULL);
			ALTER TABLE %[1]s.orders ADD CONSTRAINT orders_pair_fkey
				FOREIGN KEY (a, b) REFERENCES %[1]s.pairs (x, y) MATCH FULL NOT VALID`, schema))
		step := fmt.Sprintf(`ALTER TABLE %s.orders VALIDATE CONSTRAINT orders_pair_fkey`, schema)
		assertFinderMatchesRefusal(t, pool, schema, step, constraintDef(t, pool, schema, "orders_pair_fkey"), "23503", 2)
	})

	// The finder keeps the literal's two spaces and the || operator, so it
	// selects the row the CHECK refuses and not the one it allows.
	t.Run("check with a spaced literal and concatenation", func(t *testing.T) {
		schema := freshSchema(t, pool, "check_literal")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (
				id bigint PRIMARY KEY,
				name text,
				note text
			);
			INSERT INTO %[1]s.orders VALUES (1, 'a  b', 'n'), (2, 'a b', 'n'), (3, 'c', 'y'), (4, NULL, 'n')`, schema))
		step := fmt.Sprintf(`ALTER TABLE %s.orders ADD CONSTRAINT orders_name_check CHECK (name <> 'a  b' AND note || 'x' <> 'yx')`, schema)
		assertFinderMatchesRefusal(t, pool, schema, step, "", "23514", 2)
	})

	// The helper CHECK a plan validates ahead of SET NOT NULL is refused by
	// each row holding NULL.
	t.Run("not null helper", func(t *testing.T) {
		schema := freshSchema(t, pool, "not_null")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (
				id bigint PRIMARY KEY,
				total numeric
			);
			INSERT INTO %[1]s.orders VALUES (1, NULL), (2, 3), (3, NULL);
			ALTER TABLE %[1]s.orders ADD CONSTRAINT orders_total_not_null CHECK (total IS NOT NULL) NOT VALID`, schema))
		step := fmt.Sprintf(`ALTER TABLE %s.orders VALIDATE CONSTRAINT orders_total_not_null`, schema)
		assertFinderMatchesRefusal(t, pool, schema, step, constraintDef(t, pool, schema, "orders_total_not_null"), "23514", 2)
	})
}

// assertFinderMatchesRefusal runs step, which must fail with sqlstate, then
// runs the finder StepRowCheck reads from it and checks it lists want rows.
func assertFinderMatchesRefusal(t *testing.T, pool *pgxpool.Pool, schema, step, validatedDef, sqlstate string, want int) {
	t.Helper()
	_, err := pool.Exec(t.Context(), step)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "step %q: want a server refusal, got %v", step, err)
	require.Equal(t, sqlstate, pgErr.Code, pgErr.Message)

	check, ok, err := statement.StepRowCheck(schema, "orders", step, validatedDef, 20)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, check.Finder)
	rows, err := pool.Query(t.Context(), check.Finder)
	require.NoError(t, err, check.Finder)
	listed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) { return struct{}{}, nil })
	require.NoError(t, err, check.Finder)
	assert.Len(t, listed, want, check.Finder)
}

// freshSchema creates a schema for one case and drops it when the case ends.
func freshSchema(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	schema := "row_check_" + name
	exec(t, pool, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Logf("drop schema %s: %v", schema, err)
		}
	})
	return schema
}

// exec runs sql on pool.
func exec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

// constraintDef is the definition the catalog prints for a constraint, which
// stands in for a VALIDATE CONSTRAINT step's own.
func constraintDef(t *testing.T, pool *pgxpool.Pool, schema, name string) string {
	t.Helper()
	var def string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_catalog.pg_get_constraintdef(c.oid)
		FROM pg_catalog.pg_constraint c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = $1 AND c.conname = $2`, schema, name).Scan(&def))
	return def
}

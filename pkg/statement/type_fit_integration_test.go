package statement_test

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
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

// Two-oracle check: for each type change below, the rows the finder
// StepTypeFit reads from the step lists are exactly the rows whose value the
// server refuses to assign to the new type, tried one row at a time. The step
// itself fails on them, and runs once they are deleted. Each case runs in its
// own schema, with the live type read from the catalog as a plan carries it.
func TestStepTypeFitFinderListsTheRowsTheServerRefuses(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// Trailing spaces past the bound are dropped, so 'abcd   ' fits; any
	// other excess is refused, counted in characters rather than bytes. A
	// table that inherits from orders is retyped with it, so its rows count.
	t.Run("text to varchar", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_varchar")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v text);
			CREATE TABLE %[1]s.orders_archive () INHERITS (%[1]s.orders);
			INSERT INTO %[1]s.orders VALUES
				(1, 'ab'), (2, 'abcd'), (3, 'abcd   '), (4, 'abcde'), (5, 'abc  e'),
				(6, NULL), (7, 'éééé'), (8, 'ééééé'), (9, '');
			INSERT INTO %[1]s.orders_archive VALUES (10, 'abcdefgh'), (11, 'ok')`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "varchar(4)", "22001", []int64{4, 5, 8, 10})
	})

	t.Run("varchar to char", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_char")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v varchar(32));
			INSERT INTO %[1]s.orders VALUES (1, 'ab'), (2, 'abc '), (3, 'abcd'), (4, 'abc    ')`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "char(3)", "22001", []int64{3})
	})

	// Each value rounds to two places first, so 9999.995 becomes 10000.00
	// and no longer fits; -9999.994 rounds down and does. NaN fits and an
	// infinity does not. The widest value an unbounded numeric holds, whose
	// rounding carries past numeric's own limit, is listed rather than
	// failing the finder.
	t.Run("numeric to a narrower numeric", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_numeric")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v numeric);
			INSERT INTO %[1]s.orders VALUES
				(1, 9999.99), (2, 9999.995), (3, -9999.994), (4, 10000), (5, 'NaN'),
				(6, 'Infinity'), (7, '-Infinity'), (8, 0.001), (9, NULL), (10, -10000.5),
				(11, CAST(repeat('9', 131072) || '.995' AS numeric))`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "numeric(6,2)", "22003", []int64{2, 4, 6, 7, 10, 11})
	})

	t.Run("bounded numeric to fewer places", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_numeric_scale")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v numeric(7,3));
			INSERT INTO %[1]s.orders VALUES (1, 9999.994), (2, 9999.995), (3, -9999.999), (4, 12.5)`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "numeric(6,2)", "22003", []int64{2, 3})
	})

	t.Run("integer to numeric", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_int_numeric")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v integer);
			INSERT INTO %[1]s.orders VALUES (1, 9999), (2, 10000), (3, -9999), (4, -10000), (5, 0)`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "numeric(4)", "22003", []int64{2, 4})
	})

	// A partitioned table is retyped across its partitions, so the finder
	// reads every one.
	t.Run("bigint to integer on a partitioned table", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_bigint")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint, v bigint) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.orders_low PARTITION OF %[1]s.orders FOR VALUES FROM (0) TO (100);
			CREATE TABLE %[1]s.orders_high PARTITION OF %[1]s.orders FOR VALUES FROM (100) TO (200);
			INSERT INTO %[1]s.orders VALUES
				(1, 2147483647), (2, 2147483648), (101, -2147483648), (102, -2147483649), (103, NULL)`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "integer", "22003", []int64{2, 102})
	})

	t.Run("integer to smallint", func(t *testing.T) {
		schema := freshSchema(t, pool, "fit_int")
		exec(t, pool, fmt.Sprintf(`
			CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, v integer);
			INSERT INTO %[1]s.orders VALUES (1, 32767), (2, 32768), (3, -32768), (4, -32769)`, schema))
		assertTypeFitMatchesRefusal(t, pool, schema, "smallint", "22003", []int64{2, 4})
	})
}

// assertTypeFitMatchesRefusal retypes schema.orders.v to newType. It checks
// that the rows the server refuses to assign one at a time are want, that
// the finder StepTypeFit reads from the step lists exactly those rows, that
// the step fails with sqlstate, and that it runs once those rows are gone.
func assertTypeFitMatchesRefusal(t *testing.T, pool *pgxpool.Pool, schema, newType, sqlstate string, want []int64) {
	t.Helper()
	var liveType string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_catalog.format_type(a.atttypid, a.atttypmod)
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid = pg_catalog.to_regclass($1) AND a.attname = 'v'`, schema+".orders").Scan(&liveType))

	exec(t, pool, fmt.Sprintf(`CREATE TABLE %s.probe (v %s)`, schema, newType))
	ids := collectIDs(t, pool, fmt.Sprintf(`SELECT id FROM %s.orders ORDER BY id`, schema))
	var refused []int64
	for _, id := range ids {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %[1]s.probe (v) SELECT v FROM %[1]s.orders WHERE id = $1`, schema), id)
		if err == nil {
			continue
		}
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "assign row %d: %v", id, err)
		require.Equal(t, sqlstate, pgErr.Code, pgErr.Message)
		refused = append(refused, id)
	}
	require.Equal(t, want, refused, "the rows the server refuses to assign to %s", newType)

	step := fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN v TYPE %s`, schema, newType)
	check, ok, err := statement.StepTypeFit(statement.RowTable{Schema: schema, Table: "orders"}, step, liveType, 20)
	require.NoError(t, err)
	require.True(t, ok, "step %q from %q checks no type fit", step, liveType)
	require.NotEmpty(t, check.Finder)
	listed := collectIDs(t, pool, fmt.Sprintf(`SELECT id FROM (%s) AS f`, check.Finder))
	slices.Sort(listed)
	assert.Equal(t, want, listed, check.Finder)

	_, err = pool.Exec(t.Context(), step)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "step %q: want a server refusal, got %v", step, err)
	require.Equal(t, sqlstate, pgErr.Code, pgErr.Message)

	exec(t, pool, fmt.Sprintf(`DELETE FROM %s.orders WHERE id = ANY('{%s}'::bigint[])`, schema, joinIDs(want)))
	exec(t, pool, step)
}

// collectIDs runs query and returns its single bigint column.
func collectIDs(t *testing.T, pool *pgxpool.Pool, query string) []int64 {
	t.Helper()
	rows, err := pool.Query(t.Context(), query)
	require.NoError(t, err, query)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err, query)
	return ids
}

// joinIDs renders ids as the body of a bigint array literal.
func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

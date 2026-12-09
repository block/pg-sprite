package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An inline CHECK that existing rows break runs as far as its online
// VALIDATE, which fails with the server's check_violation: the column and
// the check, NOT VALID, were committed by the two steps before it, and the
// check already rejects every new write that breaks it. The verdict is the
// permanent data fault on the third step. Here the check compares the new
// column's default, 10, with each row's existing qty, and two rows hold
// more than 10.
func TestRunAddColumnWithInlineCheckRowsBreakFailsAtValidate(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id  bigint PRIMARY KEY,
			qty int NOT NULL
		);
		INSERT INTO %[1]s.orders VALUES (1, 5), (2, 12), (3, 40)`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders
		ADD COLUMN max_qty int NOT NULL DEFAULT 10 CONSTRAINT orders_qty_within_max CHECK (qty <= max_qty)`, schema)),
		runOptions())
	require.Error(t, err)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error rides in the chain: %v", err)
	assert.Equal(t, "23514", pgErr.Code)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeDataFault), v.Code)
	assert.Equal(t, 3, v.FailedStep, "the VALIDATE CONSTRAINT step is the third of the three")
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.orders VALIDATE CONSTRAINT orders_qty_within_max", schema), v.FailedStepSQL)
	assert.Equal(t, []string{
		fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN max_qty int NOT NULL DEFAULT 10", schema),
		fmt.Sprintf("ALTER TABLE %s.orders ADD CONSTRAINT orders_qty_within_max CHECK (qty <= max_qty) NOT VALID", schema),
	}, v.ExecutedSQL, "the column and the NOT VALID check committed before the validation failed")

	var validated bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT convalidated
		FROM pg_constraint
		WHERE conrelid = ($1 || '.orders')::regclass
		AND conname = 'orders_qty_within_max'`, schema).Scan(&validated))
	assert.False(t, validated, "the check stays NOT VALID")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.orders (id, qty) VALUES (4, 11)`, schema))
	pgErr, ok = errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "a new row that breaks the check is rejected: %v", err)
	assert.Equal(t, "23514", pgErr.Code)
}

// An unnamed inline CHECK is named as PostgreSQL would name it, passing
// over a name another table in the schema already holds: constraint names
// are looked up across the schema, so the first choice orders_status_check
// is taken and the check becomes orders_status_check1, the name the server
// gives the same statement run as written.
func TestRunAddColumnWithInlineCheckNamesItPastATakenName(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY
		);
		CREATE TABLE %[1]s.archived_orders (
			id     bigint PRIMARY KEY,
			status text CONSTRAINT orders_status_check CHECK (status <> '')
		);
		INSERT INTO %[1]s.orders SELECT g FROM generate_series(1, 50) g`, schema))
	require.NoError(t, err)

	sql := `ALTER TABLE %s.orders
		ADD COLUMN status text DEFAULT 'open' CHECK (status IN ('open', 'shipped'))`
	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(sql, schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	require.Len(t, v.ExecutedSQL, 3)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.orders VALIDATE CONSTRAINT orders_status_check1", schema), v.ExecutedSQL[2])

	// The same statement, run as written on a twin table, is the oracle
	// for the name.
	twin := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY
		);
		CREATE TABLE %[1]s.archived_orders (
			id     bigint PRIMARY KEY,
			status text CONSTRAINT orders_status_check CHECK (status <> '')
		)`, twin))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(sql, twin))
	require.NoError(t, err)
	for _, s := range []string{schema, twin} {
		var validated bool
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT convalidated
			FROM pg_constraint
			WHERE conrelid = ($1 || '.orders')::regclass
			AND conname = 'orders_status_check1'`, s).Scan(&validated), s)
		assert.True(t, validated, s)
	}
}

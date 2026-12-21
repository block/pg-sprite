package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An inline CHECK the server cannot add, here one that reads a column the
// table does not have, fails the first step, which adds the column and the
// check in one statement: the column is not left behind without its check,
// just as the submitted statement would add nothing.
func TestRunAddColumnWithAnInlineCheckTheServerCannotAddLeavesNoColumn(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY
		);
		INSERT INTO %[1]s.orders SELECT g FROM generate_series(1, 20) g`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders
		ADD COLUMN qty int DEFAULT 1 CHECK (no_such_column > 0)`, schema)),
		runOptions())
	require.Error(t, err)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error rides in the chain: %v", err)
	assert.Equal(t, "42703", pgErr.Code, "undefined_column")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, 1, v.FailedStep, "the step that adds the column and the check fails")
	assert.Empty(t, v.ExecutedSQL)

	var columns int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM pg_attribute
		WHERE attrelid = ($1 || '.orders')::regclass
		AND attname = 'qty'`, schema).Scan(&columns))
	assert.Zero(t, columns, "the column rolled back with the check")
}

// On a partitioned table, the split adds the column and the check to the
// parent and every partition, and the VALIDATE step validates the check on
// each of them, as the submitted statement would.
func TestRunAddColumnWithInlineCheckOnAPartitionedTableValidatesEveryPartition(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events FOR VALUES FROM (100) TO (200);
		INSERT INTO %[1]s.events SELECT g FROM generate_series(0, 199) g`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`ALTER TABLE %s.events
		ADD COLUMN weight int NOT NULL DEFAULT 1 CHECK (weight > 0)`, schema)),
		runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assertCheckValidatedOn(t, pool, schema, "events_weight_check", "events", "events_low", "events_high")
}

// On a table with inheritance children, the split adds the column and the
// check to the parent and every child, and the VALIDATE step validates the
// check on each of them, as the submitted statement would.
func TestRunAddColumnWithInlineCheckOnAnInheritanceParentValidatesEveryChild(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.readings (
			id bigint PRIMARY KEY
		);
		CREATE TABLE %[1]s.readings_2025 () INHERITS (%[1]s.readings);
		INSERT INTO %[1]s.readings SELECT g FROM generate_series(1, 20) g;
		INSERT INTO %[1]s.readings_2025 SELECT g FROM generate_series(21, 40) g`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`ALTER TABLE %s.readings
		ADD COLUMN weight int NOT NULL DEFAULT 1 CHECK (weight > 0)`, schema)),
		runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assertCheckValidatedOn(t, pool, schema, "readings_weight_check", "readings", "readings_2025")
}

// assertCheckValidatedOn asserts that each table in schema carries a
// validated constraint named name.
func assertCheckValidatedOn(t *testing.T, pool *pgxpool.Pool, schema, name string, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var validated bool
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT convalidated
			FROM pg_constraint
			WHERE conrelid = ($1 || '.' || $2)::regclass
			AND conname = $3`, schema, table, name).Scan(&validated), table)
		assert.True(t, validated, table)
	}
}

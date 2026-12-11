package migrate_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// hierarchyPool is a pool on a fresh schema of the shared test database.
func hierarchyPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, testutil.NewSchema(t, pool)
}

// checkOn returns the definition of the constraint named name on
// schema.table, and whether it is validated.
func checkOn(t *testing.T, pool *pgxpool.Pool, schema, table, name string) (def string, validated bool) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_get_constraintdef(c.oid), c.convalidated
		FROM pg_constraint c
		WHERE c.conrelid = format('%I.%I', $1::text, $2::text)::regclass
		AND c.conname = $3`, schema, table, name).Scan(&def, &validated), table)
	return def, validated
}

// On a partitioned table, the swap replaces the rule on the parent and on
// every partition, and the VALIDATE step validates it on each of them, as
// the submitted statement would.
func TestRunReplacesACheckOnAPartitionedTableAndEveryPartition(t *testing.T) {
	pool, schema := hierarchyPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id  bigint NOT NULL,
			qty int NOT NULL,
			CONSTRAINT events_qty_check CHECK (qty > 0)
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE TABLE %[1]s.events_high PARTITION OF %[1]s.events FOR VALUES FROM (100) TO (200);
		INSERT INTO %[1]s.events SELECT g, 5 FROM generate_series(0, 199) g`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
		ALTER TABLE %s.events
		    DROP CONSTRAINT events_qty_check,
		    ADD CONSTRAINT events_qty_check CHECK (qty > 1)`, schema)),
		destructiveOptions(schema+".events"))
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s", v.Detail)
	require.Len(t, v.ExecutedSQL, 2)
	for _, table := range []string{"events", "events_low", "events_high"} {
		def, validated := checkOn(t, pool, schema, table, "events_qty_check")
		assert.Equal(t, "CHECK ((qty > 1))", def, table)
		assert.True(t, validated, table)
	}
}

// On a table with inheritance children, the swap replaces the rule on the
// parent and on the child that inherits it, and the VALIDATE step validates
// it on both, as the submitted statement would.
func TestRunReplacesACheckOnAnInheritanceParentAndItsChild(t *testing.T) {
	pool, schema := hierarchyPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.readings (
			id  bigint PRIMARY KEY,
			qty int NOT NULL,
			CONSTRAINT readings_qty_check CHECK (qty > 0)
		);
		CREATE TABLE %[1]s.readings_2025 () INHERITS (%[1]s.readings);
		INSERT INTO %[1]s.readings SELECT g, 5 FROM generate_series(1, 20) g;
		INSERT INTO %[1]s.readings_2025 SELECT g, 5 FROM generate_series(21, 40) g`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
		ALTER TABLE %s.readings
		    DROP CONSTRAINT readings_qty_check,
		    ADD CONSTRAINT readings_qty_check CHECK (qty > 1)`, schema)),
		destructiveOptions(schema+".readings"))
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s", v.Detail)
	for _, table := range []string{"readings", "readings_2025"} {
		def, validated := checkOn(t, pool, schema, table, "readings_qty_check")
		assert.Equal(t, "CHECK ((qty > 1))", def, table)
		assert.True(t, validated, table)
	}
}

// A child that declares its own CHECK of the same name keeps it when the
// parent's is dropped, so the add cannot recurse onto it: the swap fails
// with the server's duplicate_object, and, as one statement, rolls back
// whole. The parent keeps its old rule, validated, and nothing committed.
func TestRunReplacingACheckAChildAlsoDeclaresChangesNothing(t *testing.T) {
	pool, schema := hierarchyPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.readings (
			id  bigint PRIMARY KEY,
			qty int NOT NULL,
			CONSTRAINT readings_qty_check CHECK (qty > 0)
		);
		CREATE TABLE %[1]s.readings_2025 (
			CONSTRAINT readings_qty_check CHECK (qty > 0)
		) INHERITS (%[1]s.readings)`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
		ALTER TABLE %s.readings
		    DROP CONSTRAINT readings_qty_check,
		    ADD CONSTRAINT readings_qty_check CHECK (qty > 1)`, schema)),
		destructiveOptions(schema+".readings"))
	require.Error(t, err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	assert.Equal(t, 1, v.FailedStep)
	assert.Equal(t, "42710", v.SQLState, "duplicate_object")
	assert.Empty(t, v.ExecutedSQL)

	def, validated := checkOn(t, pool, schema, "readings", "readings_qty_check")
	assert.Equal(t, "CHECK ((qty > 0))", def, "the old rule is untouched")
	assert.True(t, validated)
}

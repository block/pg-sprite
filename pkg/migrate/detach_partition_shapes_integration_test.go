package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// seedSubPartitionedEvents creates events, range-partitioned by day, whose
// 2024 partition is itself list-partitioned by region. Each 2024 region
// holds 50 rows and the 2025 partition 100.
func seedSubPartitionedEvents(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL,
			day date NOT NULL,
			region text NOT NULL,
			PRIMARY KEY (id, day, region)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.events_2024 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2024-01-01') TO ('2025-01-01')
			PARTITION BY LIST (region);
		CREATE TABLE %[1]s.events_2024_eu PARTITION OF %[1]s.events_2024
			FOR VALUES IN ('eu');
		CREATE TABLE %[1]s.events_2024_us PARTITION OF %[1]s.events_2024
			FOR VALUES IN ('us');
		CREATE TABLE %[1]s.events_2025 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
		INSERT INTO %[1]s.events SELECT g, date '2024-06-01', 'eu' FROM generate_series(1, 50) g;
		INSERT INTO %[1]s.events SELECT g, date '2024-06-01', 'us' FROM generate_series(1, 50) g;
		INSERT INTO %[1]s.events SELECT g, date '2025-06-01', 'eu' FROM generate_series(1, 100) g`, schema))
	require.NoError(t, err)
	return schema
}

// partitionOf reports whether schema.child is a partition of
// schema.parent, and whether its detach is pending.
func partitionOf(t *testing.T, pool *pgxpool.Pool, schema, parent, child string) (attached, pending bool) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
		SELECT true, inhdetachpending
		  FROM pg_inherits
		 WHERE inhrelid = (quote_ident($1) || '.' || quote_ident($3))::regclass
		   AND inhparent = (quote_ident($1) || '.' || quote_ident($2))::regclass`,
		schema, parent, child).Scan(&attached, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false
	}
	require.NoError(t, err)
	return attached, pending
}

// countRows counts the rows a query of schema.table reads, its partitions'
// included.
func countRows(t *testing.T, pool *pgxpool.Pool, schema, table string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(
		"SELECT count(*) FROM %s", pgx.Identifier{schema, table}.Sanitize())).Scan(&n))
	return n
}

// A table that is itself a partition detaches one of its own partitions
// concurrently: PostgreSQL refuses a concurrent detach only in a
// transaction block or beside a DEFAULT partition of the table detached
// from, and events_2024 has none. The leaf keeps its rows as a table of its
// own, and events_2024 stays a partition of events.
func TestRunDetachesALeafFromAPartitionThatIsItselfAPartition(t *testing.T) {
	pool := detachPool(t)
	schema := seedSubPartitionedEvents(t, pool)
	opts := runOptions()
	opts.AllowDestructive = schema + ".events_2024"

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events_2024 DETACH PARTITION %[1]s.events_2024_eu", schema)), opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, []string{fmt.Sprintf(
		"ALTER TABLE %[1]s.events_2024 DETACH PARTITION %[1]s.events_2024_eu CONCURRENTLY", schema)}, v.ExecutedSQL)
	attached, _ := partitionOf(t, pool, schema, "events_2024", "events_2024_eu")
	assert.False(t, attached, "the leaf left events_2024")
	attached, pending := partitionOf(t, pool, schema, "events", "events_2024")
	assert.True(t, attached, "events_2024 is still a partition of events")
	assert.False(t, pending)
	assert.Equal(t, 50, countRows(t, pool, schema, "events_2024_eu"), "the detached leaf keeps its rows")
	assert.Equal(t, 50, countRows(t, pool, schema, "events_2024"), "the us leaf's rows")
	assert.Equal(t, 150, countRows(t, pool, schema, "events"), "the us leaf's 50 rows and the 2025 partition's 100")
}

// A partition that is itself partitioned detaches concurrently with its
// whole subtree: PostgreSQL has no rule against it, and the detached table
// stays partitioned, its leaves and their rows with it.
func TestRunDetachesAPartitionThatIsItselfPartitioned(t *testing.T) {
	pool := detachPool(t)
	schema := seedSubPartitionedEvents(t, pool)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024", schema)), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, []string{fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024 CONCURRENTLY", schema)}, v.ExecutedSQL)
	attached, _ := partitionOf(t, pool, schema, "events", "events_2024")
	assert.False(t, attached, "events_2024 left events")
	for _, leaf := range []string{"events_2024_eu", "events_2024_us"} {
		attached, pending := partitionOf(t, pool, schema, "events_2024", leaf)
		assert.True(t, attached, "%s is still a partition of the detached events_2024", leaf)
		assert.False(t, pending, leaf)
	}
	assert.Equal(t, 100, countRows(t, pool, schema, "events_2024"), "the detached subtree keeps its rows")
	assert.Equal(t, 100, countRows(t, pool, schema, "events"), "the 2025 partition's rows")
}

// A foreign key that references the table is checked before the detach's
// first transaction commits: PostgreSQL refuses to detach a partition
// holding a referenced row (foreign_key_violation), so the run fails with
// execution-failed, nothing committed, and the partition is still attached
// and not pending. Once no row references the partition, the same
// statement detaches it, and the referencing rows into the other partition
// still hold.
func TestRunDetachFromAReferencedTableFailsWhileARowReferencesThePartition(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.event_notes (
			id bigint PRIMARY KEY,
			event_id bigint NOT NULL,
			event_day date NOT NULL,
			FOREIGN KEY (event_id, event_day) REFERENCES %[1]s.events (id, day)
		);
		INSERT INTO %[1]s.event_notes VALUES (1, 1, date '2024-06-01');
		INSERT INTO %[1]s.event_notes VALUES (2, 1, date '2025-06-01')`, schema))
	require.NoError(t, err)
	sql := fmt.Sprintf("ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024", schema)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), detachOptions(schema))
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23503", pgErr.Code, "foreign_key_violation: event_notes row 1 references a row in events_2024")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	attached, pending := partitionState(t, pool, schema, "events_2024")
	assert.True(t, attached, "the check failed before the first transaction committed")
	assert.False(t, pending, "the check failed before the first transaction committed")

	_, err = pool.Exec(t.Context(), fmt.Sprintf("DELETE FROM %s.event_notes WHERE id = 1", schema))
	require.NoError(t, err)
	v, err = migrate.Run(t.Context(), pool, parseOne(t, sql), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	attached, _ = partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached)
	assert.Equal(t, 100, countRows(t, pool, schema, "events_2024"), "the detached partition keeps its rows")
	assert.Equal(t, 1, countRows(t, pool, schema, "event_notes"), "the note into events_2025 still holds")
}

// An unqualified partition name resolves under the search_path the step
// runs under, the table's schema first, so a rerun that names the partition
// without its schema finds the detach an earlier run left pending and
// finishes it with FINALIZE. A same-named table in public, which the
// pool's default search_path would find, is not the one finished.
func TestRunFinishesAPendingDetachNamedWithoutItsSchema(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	_, err := pool.Exec(t.Context(), `
		CREATE TABLE public.events_2024 (
			id bigint NOT NULL
		)`)
	require.NoError(t, err)
	leaveDetachPending(t, pool, schema, "events_2024")

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %s.events DETACH PARTITION events_2024", schema)), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Contains(t, v.Detail, "left detach-pending by an earlier run")
	attached, _ := partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached, "the rerun finished the pending detach")
	assert.Equal(t, 100, countRows(t, pool, schema, "events_2024"), "the detached partition keeps its rows")
	assert.Equal(t, 0, countRows(t, pool, "public", "events_2024"), "the table in public was not touched")
}

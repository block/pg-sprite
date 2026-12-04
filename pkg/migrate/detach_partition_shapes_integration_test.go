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

// partitionOf reports whether child is a partition of parent, and whether
// its detach is pending. The two may live in different schemas.
func partitionOf(t *testing.T, pool *pgxpool.Pool, parent, child pgx.Identifier) (attached, pending bool) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
		SELECT true, inhdetachpending
		  FROM pg_inherits
		 WHERE inhrelid = $2::regclass
		   AND inhparent = $1::regclass`,
		parent.Sanitize(), child.Sanitize()).Scan(&attached, &pending)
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
func TestRunDetachesALeafFromAMidLevelPartition(t *testing.T) {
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
	attached, _ := partitionOf(t, pool, pgx.Identifier{schema, "events_2024"}, pgx.Identifier{schema, "events_2024_eu"})
	assert.False(t, attached, "the leaf left events_2024")
	attached, pending := partitionState(t, pool, schema, "events_2024")
	assert.True(t, attached, "events_2024 is still a partition of events")
	assert.False(t, pending)
	assert.Equal(t, 50, countRows(t, pool, schema, "events_2024_eu"), "the detached leaf keeps its rows")
	assert.Equal(t, 50, countRows(t, pool, schema, "events_2024"), "the us leaf's rows")
	assert.Equal(t, 150, countRows(t, pool, schema, "events"), "the us leaf's 50 rows and the 2025 partition's 100")
}

// While a leaf's concurrent detach from events_2024 waits for a
// transaction that still reads events, writes through the root to the
// sibling leaf and to the 2025 partition keep committing under a short
// lock_timeout: the detach holds SHARE UPDATE EXCLUSIVE on events_2024,
// which a write through the root's ROW EXCLUSIVE does not wait for. Once
// the reader ends, the detach finishes.
func TestRunDetachesALeafFromAMidLevelPartitionWhileWritesThroughTheRootCommit(t *testing.T) {
	pool := detachPool(t)
	schema := seedSubPartitionedEvents(t, pool)
	endReader, reader := openReader(t, pool, schema)
	opts := runOptions()
	opts.AllowDestructive = schema + ".events_2024"

	type result struct {
		v   verdict.Verdict
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
			"ALTER TABLE %[1]s.events_2024 DETACH PARTITION %[1]s.events_2024_eu", schema)), opts)
		done <- result{v, err}
	}()
	waitForDetachToWait(t, pool, reader)

	for i := 1; i <= 10; i++ {
		day := "2024-07-01"
		if i%2 == 0 {
			day = "2025-07-01"
		}
		tx, err := pool.Begin(t.Context())
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), "SET LOCAL lock_timeout = '500ms'")
		require.NoError(t, err)
		_, err = tx.Exec(t.Context(), fmt.Sprintf(
			"INSERT INTO %s.events VALUES ($1, $2::date, 'us')", schema), 1000+i, day)
		require.NoError(t, err, "a write through the root to %s commits while the detach waits", day)
		require.NoError(t, tx.Commit(t.Context()))
	}
	select {
	case res := <-done:
		t.Fatalf("the detach finished while the reader was still open: %+v, %v", res.v, res.err)
	default:
	}
	endReader()

	res := <-done
	require.NoError(t, res.err)
	assert.Equal(t, verdict.OutcomeExecuted, res.v.Outcome)
	attached, _ := partitionOf(t, pool, pgx.Identifier{schema, "events_2024"}, pgx.Identifier{schema, "events_2024_eu"})
	assert.False(t, attached, "the leaf left events_2024")
	assert.Equal(t, 55, countRows(t, pool, schema, "events_2024"), "the us leaf's 50 rows and the 5 written into it during the detach")
	assert.Equal(t, 160, countRows(t, pool, schema, "events"), "events_2024's 55 rows and the 2025 partition's 100 and 5")
	assert.Equal(t, 50, countRows(t, pool, schema, "events_2024_eu"), "the detached leaf keeps its rows")
}

// A partition that is itself partitioned detaches concurrently with its
// whole subtree: PostgreSQL has no rule against it, and the detached table
// stays partitioned, its leaves and their rows with it.
func TestRunDetachesAMidLevelPartitionWithItsLeaves(t *testing.T) {
	pool := detachPool(t)
	schema := seedSubPartitionedEvents(t, pool)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024", schema)), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, []string{fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024 CONCURRENTLY", schema)}, v.ExecutedSQL)
	attached, _ := partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached, "events_2024 left events")
	for _, leaf := range []string{"events_2024_eu", "events_2024_us"} {
		attached, pending := partitionOf(t, pool, pgx.Identifier{schema, "events_2024"}, pgx.Identifier{schema, leaf})
		assert.True(t, attached, "%s is still a partition of the detached events_2024", leaf)
		assert.False(t, pending, leaf)
	}
	assert.Equal(t, 100, countRows(t, pool, schema, "events_2024"), "the detached subtree keeps its rows")
	assert.Equal(t, 100, countRows(t, pool, schema, "events"), "the 2025 partition's rows")
}

// The DEFAULT partition that refuses a concurrent detach is the one of the
// table detached from. With
//
//	CREATE TABLE events_2024_other PARTITION OF events_2024 DEFAULT
//
// detaching a leaf from events_2024 is refused as by design, naming the
// DEFAULT partition, and nothing runs; detaching events_2024 itself from
// events, which has no DEFAULT partition, runs concurrently, the DEFAULT
// partition inside the subtree leaving with it.
func TestRunDetachChecksTheDefaultPartitionOfTheTableItDetachesFrom(t *testing.T) {
	pool := detachPool(t)
	schema := seedSubPartitionedEvents(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_2024_other PARTITION OF %[1]s.events_2024
			DEFAULT`, schema))
	require.NoError(t, err)
	leaf := runOptions()
	leaf.AllowDestructive = schema + ".events_2024"

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events_2024 DETACH PARTITION %[1]s.events_2024_eu", schema)), leaf)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassByDesign, v.Class)
	assert.Contains(t, v.Detail, schema+".events_2024_other")
	attached, pending := partitionOf(t, pool, pgx.Identifier{schema, "events_2024"}, pgx.Identifier{schema, "events_2024_eu"})
	assert.True(t, attached, "nothing ran")
	assert.False(t, pending, "nothing ran")

	v, err = migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024", schema)), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "a DEFAULT partition inside the detached subtree does not refuse it: %s", v.Detail)
	assert.Equal(t, []string{fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024 CONCURRENTLY", schema)}, v.ExecutedSQL)
	attached, _ = partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached, "events_2024 left events")
	attached, _ = partitionOf(t, pool, pgx.Identifier{schema, "events_2024"}, pgx.Identifier{schema, "events_2024_other"})
	assert.True(t, attached, "the DEFAULT partition left with its parent")
}

// A foreign key that references the table is checked before the detach's
// first transaction commits: PostgreSQL refuses to detach a partition
// holding a referenced row (foreign_key_violation, naming the referencing
// table), so the run fails with the permanent data-fault — every rerun
// meets the same row until it is gone — nothing committed, and the
// partition is still attached and not pending. Once no row references the
// partition, the same statement detaches it, and the foreign key still
// guards the partition that stayed: the row event_notes 2 references
// cannot be deleted.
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
	assert.Equal(t, "event_notes", pgErr.TableName, "the violation names the referencing table")
	assert.Equal(t, string(executor.CodeDataFault), v.Code)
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

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		DELETE FROM %s.events
		WHERE id = 1
		  AND day = date '2025-06-01'`, schema))
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "23503", pgErr.Code, "event_notes row 2 still references the 2025 partition")
}

// An unqualified partition name resolves under the search_path the step
// runs under, the table's schema first, so a rerun that names the partition
// without its schema finds the detach an earlier run left pending and
// finishes it with FINALIZE. A same-named table in public, which the
// pool's default search_path would find, is not the one finished, and
// keeps its row.
func TestRunFinishesAPendingDetachNamedWithoutItsSchema(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	_, err := pool.Exec(t.Context(), `
		CREATE TABLE public.events_2024 (
			id bigint NOT NULL
		);
		INSERT INTO public.events_2024 VALUES (1)`)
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
	assert.Equal(t, 1, countRows(t, pool, "public", "events_2024"), "the table in public was not touched")
}

// A first run that names the partition without its schema detaches the
// partition in the table's own schema, the first on the search_path the
// step runs under. events also has a same-named partition in public,
//
//	CREATE TABLE public.events_2024 PARTITION OF events
//		FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')
//
// which the pool's default search_path would find; it stays attached with
// its row.
func TestRunDetachesTheUnqualifiedPartitionOfTheTablesOwnSchema(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE public.events_2024 PARTITION OF %s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		INSERT INTO public.events_2024 VALUES (1, date '2026-06-01')`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %s.events DETACH PARTITION events_2024", schema)), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	attached, _ := partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached, "the partition in the table's own schema was detached")
	attached, pending := partitionOf(t, pool, pgx.Identifier{schema, "events"}, pgx.Identifier{"public", "events_2024"})
	assert.True(t, attached, "the same-named partition in public stays attached")
	assert.False(t, pending)
	assert.Equal(t, 100, countRows(t, pool, schema, "events_2024"), "the detached partition keeps its rows")
	assert.Equal(t, 101, countRows(t, pool, schema, "events"), "the 2025 partition's 100 rows and public.events_2024's one")
}

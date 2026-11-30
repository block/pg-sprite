package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Running a detach again after it finished reports the partition as
// already detached instead of failing: the rerun reads the catalog first,
// finds events_2024 a table of its own with the columns of events, and
// runs nothing. Both forms of the statement report it, the plain one
// pg-sprite rewrites to CONCURRENTLY and the concurrent one as written.
func TestRunReportsAPartitionItDetachedAsAlreadyDetachedOnARerun(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	plain := fmt.Sprintf("ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024", schema)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, plain), detachOptions(schema))
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	require.False(t, v.AlreadyDetached, "the first run detached the partition")

	for _, sql := range []string{plain, plain + " CONCURRENTLY"} {
		v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), detachOptions(schema))
		require.NoError(t, err, sql)
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, sql)
		assert.True(t, v.AlreadyDetached, sql)
		assert.Empty(t, v.ExecutedSQL, "nothing ran: %s", sql)
		assert.Empty(t, v.Code, sql)
	}
	attached, _ := partitionState(t, pool, schema, "events_2024")
	assert.False(t, attached)
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(
		"SELECT count(*) FROM %s.events_2024", schema)).Scan(&rows))
	assert.Equal(t, 100, rows, "the detached table keeps its rows")
}

// A concurrent detach the server finished after its client went away
// leaves no trace a rerun could finish: the partition is simply a table of
// its own. The detach here runs outside pg-sprite, standing in for that
// session, and the rerun through pg-sprite reports the partition as already
// detached.
func TestRunReportsADetachFinishedOutsidePgSpriteAsAlreadyDetached(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	sql := fmt.Sprintf("ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2024 CONCURRENTLY", schema)
	_, err := pool.Exec(t.Context(), sql)
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), detachOptions(schema))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.AlreadyDetached)
}

// A detach that names a table that does not exist has no partition to
// report detached, so the statement runs and PostgreSQL's error fails the
// run as before.
func TestRunFailsADetachOfATableThatDoesNotExist(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2023 CONCURRENTLY", schema)), detachOptions(schema))
	require.Error(t, err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	assert.False(t, v.AlreadyDetached)
}

// A table that carries the partition's name but not the columns of the
// table was never its partition, so the detach is not reported as done:
// the statement runs and PostgreSQL's error fails the run.
func TestRunFailsADetachOfATableWithOtherColumns(t *testing.T) {
	pool := detachPool(t)
	schema := seedEvents(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.events_2023 (
			id bigint NOT NULL,
			note text
		)`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(
		"ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2023 CONCURRENTLY", schema)), detachOptions(schema))
	require.Error(t, err)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	assert.False(t, v.AlreadyDetached)
}

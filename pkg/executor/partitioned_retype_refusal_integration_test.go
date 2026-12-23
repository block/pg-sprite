package executor_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests hold the online partitioned retype's refusals to what an
// importer sees: each one reaches the caller of RetypePartitionedColumn as
// an exported sentinel errors.Is matches, with its outcome code, and leaves
// the column as it was.

// retypeEvents creates events, partitioned by day, whose code column the
// retypes below widen from varchar(10). No index reads code yet.
func (f partitionedFixture) retypeEvents(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL,
			code varchar(10) NOT NULL,
			day date NOT NULL
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.events_2027 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
		INSERT INTO %[1]s.events VALUES
			(1, 'a', '2026-03-01'),
			(2, 'b', '2027-03-01')`, f.schema)
}

// retypeEventsCode runs RetypePartitionedColumn for the widening of
// events.code to varchar(20).
func (f partitionedFixture) retypeEventsCode(t *testing.T) error {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(`ALTER TABLE %s.events ALTER COLUMN code TYPE varchar(20)`, f.schema))
	require.NoError(t, err)
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
	require.NoError(t, err)
	_, err = executor.RetypePartitionedColumn(t.Context(), f.cfg, f.pool, pt, st,
		executor.Budget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second},
		executor.RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second},
		executor.ConcurrentBudget{Overall: time.Minute}, executor.RunStep{})
	return err
}

// codeType is events.code's declared type.
func (f partitionedFixture) codeType(t *testing.T) string {
	t.Helper()
	var typ string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		 WHERE attrelid = format('%I.events', $1::text)::regclass AND attname = 'code'`, f.schema).Scan(&typ))
	return typ
}

// A partitioned index created ON ONLY and never filled is invalid: a
// partition has no index attached under it, so there is nothing to copy
// partition by partition. The retype refuses with ErrRetypeIndexShape
// before it builds anything, and the column keeps its type.
func TestRetypePartitionedColumnRefusesAnIndexShapeWithTheExportedSentinel(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.retypeEvents(t)
		f.exec(t, `CREATE INDEX events_code_only ON ONLY %[1]s.events (code)`, f.schema)

		err := f.retypeEventsCode(t)

		require.ErrorIs(t, err, executor.ErrRetypeIndexShape)
		assert.Equal(t, executor.CodePartitionedRetypeIndexShape, executor.OutcomeCode(err))
		assert.Equal(t, "character varying(10)", f.codeType(t))
	})
}

// No partitioned index reads code, so the tree is not the one a caller
// routes here, which reads it through at least one: the retype refuses with
// ErrRetypeTreeChanged, naming the table, and changes nothing.
func TestRetypePartitionedColumnRefusesAChangedTreeWithTheExportedSentinel(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.retypeEvents(t)

		err := f.retypeEventsCode(t)

		require.ErrorIs(t, err, executor.ErrRetypeTreeChanged)
		assert.Equal(t, executor.CodePartitionedRetypeTreeChanged, executor.OutcomeCode(err))
		assert.Contains(t, err.Error(), fmt.Sprintf("no partitioned index under %s.events reads a retyped column", f.schema),
			"the refusal names the table, not its OID")
		assert.Equal(t, "character varying(10)", f.codeType(t))
	})
}

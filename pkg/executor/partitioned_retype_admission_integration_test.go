package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests are the refusals RetypePartitionedColumn makes before it
// builds a copy or takes a lock: a statement or table the retype was not
// routed for, and a pool or context the run cannot be bounded with.

// retypeInputs parses sql and preflights events, the statement and table
// RetypePartitionedColumn takes.
func (f attachProofFixture) retypeInputs(t *testing.T, sql string) (statement.Statement, preflight.PreflightedTable) {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(sql, f.schema))
	require.NoError(t, err)
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
	require.NoError(t, err)
	return st, pt
}

// buildEveryRetypeCopy builds the copies of eventsRetypeTree's partitioned
// index, as an earlier run would have, so a retype that gets past admission
// builds nothing of its own and goes straight to the swap.
func (f attachProofFixture) buildEveryRetypeCopy(t *testing.T) {
	t.Helper()
	copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
	require.NoError(t, err)
	require.Len(t, copies, 3)
}

// assertRefusedBeforeAnyCopy asserts the retype was refused as a broken
// invariant, with detail in its message, and left the column and the leaves
// as they were.
func (f attachProofFixture) assertRefusedBeforeAnyCopy(t *testing.T, err error, detail string) {
	t.Helper()
	require.ErrorIs(t, err, ErrInvariantViolation)
	assert.Contains(t, err.Error(), detail)
	assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
}

// requireEventsRetypeRefused runs sql, with %[1]s for the schema, as a
// retype of a fresh eventsRetypeTree, and asserts it is refused before any
// copy is built, with detail in its message.
func requireEventsRetypeRefused(t *testing.T, sql, detail string) {
	t.Helper()
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)

		_, err := f.retype(t, sql)

		f.assertRefusedBeforeAnyCopy(t, err, detail)
	})
}

// A plain table's column is relabeled in place with its indexes by
// PostgreSQL itself, so a plain table reaching the partitioned retype is a
// routing mistake, refused as a broken invariant.
func TestRetypePartitionedColumnRefusesAPlainTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				code varchar(10) NOT NULL
			);
			CREATE INDEX events_code_idx ON %[1]s.events (code)`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Contains(t, err.Error(), "is not a partitioned table")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

// A USING clause makes the server rewrite the column whatever the types,
// so the retype could not relabel it in place. It is refused before any
// copy is built.
func TestRetypePartitionedColumnRefusesAUsingClause(t *testing.T) {
	requireEventsRetypeRefused(t, `
		ALTER TABLE %[1]s.events
			ALTER COLUMN code TYPE varchar(20) USING code::varchar(20)`,
		"without USING or ONLY")
}

// ALTER TABLE ONLY on a partitioned table retypes no partition, which the
// server refuses, so it is not a retype the copies could carry. It is
// refused before any copy is built.
func TestRetypePartitionedColumnRefusesOnly(t *testing.T) {
	requireEventsRetypeRefused(t, `ALTER TABLE ONLY %[1]s.events ALTER COLUMN code TYPE varchar(20)`,
		"without USING or ONLY")
}

// The retype copies the indexes of the table the preflight verified, so a
// statement on any other table is a routing mistake, refused as a broken
// ST-7 invariant before any copy is built, and neither table changes.
func TestRetypePartitionedColumnRefusesAStatementOnAnotherTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			CREATE TABLE %[1]s.other (
				id bigint NOT NULL,
				code varchar(10) NOT NULL
			)`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.other ALTER COLUMN code TYPE varchar(20)`)

		f.assertRefusedBeforeAnyCopy(t, err, "ST-7")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "other", "code"))
	})
}

// A statement that retypes a column and also adds one is not only column
// retypes, which is all the copies carry, so it is refused before any copy
// is built.
func TestRetypePartitionedColumnRefusesAStatementThatAlsoAddsAColumn(t *testing.T) {
	requireEventsRetypeRefused(t, `
		ALTER TABLE %[1]s.events
			ALTER COLUMN code TYPE varchar(20),
			ADD COLUMN extra int`,
		"is not only column retypes")
}

// A pool of one connection cannot hold a copy's build session and its
// reserved verdict session at once. The retype refuses it up front even
// when an earlier run built every copy, so no build of its own would be
// there to refuse it, and the column keeps its type.
func TestRetypePartitionedColumnRefusesAPoolTooSmall(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.buildEveryRetypeCopy(t)
		small, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.url, MaxConns: 1})
		require.NoError(t, err)
		t.Cleanup(small.Close)
		st, pt := f.retypeInputs(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		_, err = RetypePartitionedColumn(t.Context(), dbconn.Config{URL: f.url}, small, pt, st, retypeBudget, retypeRetry, attachIndexBudget, RunStep{})

		require.ErrorIs(t, err, ErrPoolTooSmall)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

// A caller-owned copy budget turns statement_timeout off, which leaves the
// caller's context as the only bound, so a context that cannot be cancelled
// is refused up front, even when an earlier run built every copy and no
// build of its own would be there to refuse it. The column keeps its type.
func TestRetypePartitionedColumnRefusesACallerOwnedBudgetWithoutCancellation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.buildEveryRetypeCopy(t)
		st, pt := f.retypeInputs(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		uncancellable := context.WithoutCancel(t.Context())

		_, err := RetypePartitionedColumn(uncancellable, dbconn.Config{URL: f.url}, f.pool, pt, st, retypeBudget, retypeRetry,
			ConcurrentBudget{CallerOwned: true}, RunStep{})

		require.ErrorIs(t, err, ErrCallerOwnedNeedsCancellableContext)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

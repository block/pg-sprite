package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests change eventsRetypeTree between the copies' builds and the
// swap, the window a concurrent session has while the run builds, and run
// the swap's transaction once, as the run would next.

// The table's name now names another partitioned table: events was renamed
// and a new events created with the same columns. The swap locks the table
// by name, finds a table other than the one the run read, and refuses
// before it drops anything, so neither table's column changes and the
// partitioned index the copies were built for stays.
func TestRetypeSwapRefusesATableNameThatNowNamesAnotherTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		st, err := statement.ParseOne(fmt.Sprintf(`ALTER TABLE %s.events ALTER COLUMN code TYPE varchar(20)`, f.schema))
		require.NoError(t, err)
		swap := retypeSwap{tableOID: f.tableOID(t, "events"), schema: f.schema, table: "events", columns: []string{"code"},
			copies: map[uint32][]retypeIndexCopy{root.oid: copies}, searchPath: AttemptSearchPath(f.schema, nil)}
		f.exec(t, `
			ALTER TABLE %[1]s.events RENAME TO events_renamed;
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				code varchar(10) NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day)`)

		err = executeBoundedAttemptAs(t.Context(), f.pool, st, retypeBudget, swap.searchPath, "", swap.before, swap.after)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Contains(t, err.Error(), "ST-7")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events_renamed", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events_renamed")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// The partitioned index the copies were built for was dropped, so no
// partitioned index reads code any more. The swap refuses, since the copies
// no longer stand for the indexes the statement would rebuild, naming the
// index lost by the name the copies were built for, and the column keeps
// its type.
func TestRetypeSwapRefusesAPartitionedIndexDroppedSinceTheCopies(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `DROP INDEX %[1]s.events_code_day_key`)

		err = f.swapCodeKeyCopies(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`, root, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), fmt.Sprintf(`lost ["%s.events_code_day_key"]`, f.schema))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

// events_2026 was detached and events_2028 created, so the tree has as many
// leaves as there are copies, but the copy on events_2026 is for a
// partition no longer under the partitioned index and events_2028 has none.
// The swap refuses before it drops anything, and the column keeps its type.
func TestRetypeSwapRefusesACopyWhosePartitionLeftTheTree(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `
			ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2026;
			CREATE TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)

		err = f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), "is no longer under")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// The partitioned index is marked invalid in the catalog, as a partition
// with no index attached under it would leave it, so the copies, which
// stand for the indexes attached when they were built, may not cover it.
// The swap refuses before it drops anything, and the column keeps its type.
func TestRetypeSwapRefusesAPartitionedIndexNoLongerValid(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `
			UPDATE pg_catalog.pg_index
			   SET indisvalid = false
			 WHERE indexrelid = '%[1]s.events_code_day_key'::regclass`)

		err = f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), "is no longer valid")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// A leaf's attached index was moved to a tablespace of its own. The copy
// that would replace it is in the default tablespace, so the swap refuses
// rather than move the leaf's index, and the column keeps its type.
func TestRetypeSwapRefusesALeafIndexMovedToATablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `ALTER INDEX %[1]s.events_2026_code_region_day_idx SET TABLESPACE `+tablespace)

		err = f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Contains(t, err.Error(), "is in a tablespace of its own")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// A foreign table created as a partition after the copies were built has no
// index, which a non-unique partitioned index allows, so every leaf with an
// index still has its copy and the swap goes ahead. But a partitioned index
// created again with ON ONLY counts the foreign partition as one with no
// index attached, so it stays invalid after every copy is attached. The
// swap refuses to commit an invalid partitioned index and rolls back whole:
// the column keeps its type and the partitioned index its OID.
func TestRetypeSwapRollsBackAPartitionedIndexLeftInvalidByAForeignPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				code varchar(10) NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE INDEX events_code_idx ON %[1]s.events (code)`)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_idx", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_idx"]
		wrapper := "fdw_" + f.schema
		f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
		t.Cleanup(func() {
			_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP FOREIGN DATA WRAPPER IF EXISTS `+wrapper+` CASCADE`)
			assert.NoError(t, err)
		})
		f.exec(t, `
			CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s;
			CREATE FOREIGN TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')
				SERVER srv_%[1]s`)

		err = f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Contains(t, err.Error(), "is not a valid partitioned index after its copies were attached")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		after := f.retypeIndexes(t, "events")["events_code_idx"]
		assert.Equal(t, root.oid, after.oid, "the partitioned index was not dropped")
		assert.True(t, after.valid)
	})
}

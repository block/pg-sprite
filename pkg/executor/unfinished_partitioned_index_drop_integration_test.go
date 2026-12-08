package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// leftoverDropBudget bounds the drop's one transaction.
var leftoverDropBudget = executor.BlockingBudget{LockTimeout: 2 * time.Second, StatementTimeout: 10 * time.Second}

// eventsWithUnfinishedUniqueIndex creates a list-partitioned events table
// with two partitions and leaves what a partitioned unique index build that
// was killed after its first partition leaves: the parent's index created ON
// ONLY, events_eu's index built and attached, and events_us with none, so the
// parent's index stays invalid.
func (f partitionedFixture) eventsWithUnfinishedUniqueIndex(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.events (
		    id     bigint NOT NULL,
		    region text   NOT NULL,
		    ref    text   NOT NULL
		) PARTITION BY LIST (region);
		CREATE TABLE %[1]s.events_eu PARTITION OF %[1]s.events FOR VALUES IN ('eu');
		CREATE TABLE %[1]s.events_us PARTITION OF %[1]s.events FOR VALUES IN ('us');

		CREATE UNIQUE INDEX events_region_ref_key ON ONLY %[1]s.events (region, ref);
		CREATE UNIQUE INDEX events_eu_region_ref_key ON %[1]s.events_eu (region, ref);
		ALTER INDEX %[1]s.events_region_ref_key ATTACH PARTITION %[1]s.events_eu_region_ref_key;`, f.schema)
	parent, ok := f.indexesOn(t, "events")["events_region_ref_key"]
	require.True(t, ok)
	require.False(t, parent.valid, "events_us has no index attached, so the parent's index is invalid")
}

// leftoverDefinition reads the leftover's definition the way a plan records
// it, under the schema-then-public search_path the plan reads it under.
func (f partitionedFixture) leftoverDefinition(t *testing.T) string {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) }()
	_, err = tx.Exec(t.Context(), dbconn.LocalSearchPath(f.schema, "public"))
	require.NoError(t, err)
	live, found, err := schemadiff.ReadDroppedObject(t.Context(), tx, f.schema, "events", schemadiff.DroppedIndex, "events_region_ref_key")
	require.NoError(t, err)
	require.True(t, found)
	return live.Definition
}

// insertDuplicateRefs inserts two rows with the same region and ref into
// partition and returns the error of the second insert.
func (f partitionedFixture) insertDuplicateRefs(t *testing.T, region string) error {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.events (id, region, ref) VALUES (1, $1, 'r1')`, f.schema), region)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.events (id, region, ref) VALUES (2, $1, 'r1')`, f.schema), region)
	return err
}

func (f partitionedFixture) dropLeftover(t *testing.T) (executor.BlockingIndexDrop, error) {
	t.Helper()
	return executor.DropUnfinishedPartitionedIndex(t.Context(), f.cfg, f.pool, f.schema, "events", "events_region_ref_key",
		f.leftoverDefinition(t), leftoverDropBudget)
}

// The leftover of a killed partitioned unique index build rejects writes the
// schema no longer asks for on every partition created after it: PostgreSQL
// clones the invalid parent index onto the new partition as a valid unique
// index. The proven drop removes the parent's index and the partition index
// attached under it, and a partition created afterwards accepts the duplicate.
func TestDropUnfinishedPartitionedIndexRemovesTheLeftover(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		t.Run("the leftover rejects duplicates on a later partition", func(t *testing.T) {
			f := newFixture(t)
			f.eventsWithUnfinishedUniqueIndex(t)
			f.exec(t, `CREATE TABLE %[1]s.events_ap PARTITION OF %[1]s.events FOR VALUES IN ('ap')`, f.schema)

			err := f.insertDuplicateRefs(t, "ap")

			pgErr, ok := errors.AsType[*pgconn.PgError](err)
			require.True(t, ok, "want a unique violation, got %v", err)
			assert.Equal(t, "23505", pgErr.Code)
		})

		t.Run("the drop removes it and a later partition accepts the duplicate", func(t *testing.T) {
			f := newFixture(t)
			f.eventsWithUnfinishedUniqueIndex(t)

			rep, err := f.dropLeftover(t)

			require.NoError(t, err)
			assert.Equal(t, "events_region_ref_key", rep.Index)
			assert.NotZero(t, rep.IndexOID)
			assert.Equal(t, []string{fmt.Sprintf("%s.events_eu_region_ref_key", f.schema)}, rep.PartitionIndexes,
				"the partition index attached under the leftover goes with it")
			assert.Empty(t, f.indexesOn(t, "events"))
			assert.Empty(t, f.indexesOn(t, "events_eu"))
			f.exec(t, `CREATE TABLE %[1]s.events_ap PARTITION OF %[1]s.events FOR VALUES IN ('ap')`, f.schema)
			assert.Empty(t, f.indexesOn(t, "events_ap"), "no index is cloned onto the new partition")
			require.NoError(t, f.insertDuplicateRefs(t, "ap"))
		})
	})
}

// A partitioned index build holds the table's advisory lock for its whole
// run and nothing else between two partitions, so the lock is the proof no
// pg-sprite build is in flight: while another session holds it, the drop is
// refused before it touches anything, naming the holder.
func TestDropUnfinishedPartitionedIndexRefusesWhileTheTableLockIsHeld(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.eventsWithUnfinishedUniqueIndex(t)
		lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "events")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, lock.Release(context.WithoutCancel(t.Context()))) })

		_, err = f.dropLeftover(t)

		held, ok := errors.AsType[*dbconn.TableLockHeldError](err)
		require.True(t, ok, "want a TableLockHeldError, got %v", err)
		assert.Equal(t, lock.BackendPID(), held.Holder.PID)
		assert.Equal(t, executor.CodeTableLockHeld, executor.OutcomeCode(err))
		assert.Contains(t, f.indexesOn(t, "events"), "events_region_ref_key", "nothing was dropped")
		assert.Contains(t, f.indexesOn(t, "events_eu"), "events_eu_region_ref_key", "nothing was dropped")
	})
}

// An index build on a partition that does not hold the table's advisory
// lock, such as one an operator runs by hand, shows in
// pg_stat_progress_create_index: the drop is refused as a build in flight,
// before it queues for the partition's lock, and drops nothing.
func TestDropUnfinishedPartitionedIndexRefusesWhileAPartitionIndexIsBuilding(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.eventsWithUnfinishedUniqueIndex(t)

		build := testutil.HoldIndexBuild(t, f.pool, f.cfg.URL, fmt.Sprintf(`
			CREATE UNIQUE INDEX CONCURRENTLY events_us_region_ref_key
			    ON %s.events_us (region, ref)`, f.schema))

		_, err := f.dropLeftover(t)

		var invalid *executor.InvalidIndexError
		require.ErrorAs(t, err, &invalid)
		require.ErrorIs(t, err, executor.ErrInvalidIndexBuildInFlight)
		assert.Equal(t, build.PID, invalid.BuilderPID)
		assert.Equal(t, executor.CodeInvalidIndexBuildInFlight, executor.OutcomeCode(err))
		assert.Contains(t, f.indexesOn(t, "events"), "events_region_ref_key", "nothing was dropped")
		build.Finish(t)
	})
}

// events_eu's index, attached under the leftover, is that partition's
// replica identity:
//
//	ALTER TABLE events_eu REPLICA IDENTITY USING INDEX events_eu_region_ref_key;
//
// The drop would take it with the leftover and leave events_eu with no
// identity to key UPDATE and DELETE on, so it is refused with
// ErrUnsupportedAcceptedBlocking and drops nothing. The identity is set
// before the drop starts; the queued migrate.Run and migrate.RunDesired
// tests prove it is read again under the table's lock.
func TestDropUnfinishedPartitionedIndexRefusesAReplicaIdentityIndex(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.eventsWithUnfinishedUniqueIndex(t)
		f.exec(t, `ALTER TABLE %s.events_eu REPLICA IDENTITY USING INDEX events_eu_region_ref_key`, f.schema)

		_, err := f.dropLeftover(t)

		require.ErrorIs(t, err, executor.ErrUnsupportedAcceptedBlocking)
		assert.Contains(t, f.indexesOn(t, "events"), "events_region_ref_key", "nothing was dropped")
		assert.Contains(t, f.indexesOn(t, "events_eu"), "events_eu_region_ref_key", "nothing was dropped")
	})
}

// A build that attached the last partition's index after the plan was made
// turned the index valid: it is no longer an unfinished build's leftover, so
// the drop refuses it as drift, read by OID under the table's lock, and
// drops nothing.
func TestDropUnfinishedPartitionedIndexRefusesAnIndexThatTurnedValid(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.eventsWithUnfinishedUniqueIndex(t)
		definition := f.leftoverDefinition(t)
		f.exec(t, `
			CREATE UNIQUE INDEX events_us_region_ref_key ON %[1]s.events_us (region, ref);
			ALTER INDEX %[1]s.events_region_ref_key ATTACH PARTITION %[1]s.events_us_region_ref_key;`, f.schema)
		require.True(t, f.indexesOn(t, "events")["events_region_ref_key"].valid)

		_, err := executor.DropUnfinishedPartitionedIndex(t.Context(), f.cfg, f.pool, f.schema, "events", "events_region_ref_key",
			definition, leftoverDropBudget)

		require.ErrorIs(t, err, executor.ErrDroppedIndexDrift)
		assert.Contains(t, f.indexesOn(t, "events"), "events_region_ref_key", "nothing was dropped")
	})
}

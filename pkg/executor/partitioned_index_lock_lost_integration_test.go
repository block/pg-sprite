package executor_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// While CREATE UNIQUE INDEX pt150_b_region_uq ON pt150 (b, region) builds
// the eu partition's index, the session holding pt150's table lock is
// terminated. Once the lock's keepalive reports the loss, the build stops:
// the eu build is cancelled, and with no lock to exclude another run the
// cleanup after the stop drops nothing. The parent's ON ONLY index and eu's
// invalid index stay, and the error, coded invariant-violation, names both
// as typed leftovers with the statement that removes each.
func TestBuildPartitionedIndexNamesWhatItLeftWhenItsLockSessionIsTerminated(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t)
		release := holdSnapshot(t, f, `SELECT 1`)
		leaf := f.derived(t, "pt150_b_region_uq", "pt150_eu")

		var v verdict.Verdict
		_, err := runAndStop(t, migrateBuild(t, f, f.pool, nil, &v), f.buildWaitsForSnapshots(t, "pt150_eu"), func(context.CancelFunc) {
			holder, found, err := dbconn.LookupTableLockHolder(t.Context(), f.pool, f.schema, "pt150")
			require.NoError(t, err)
			require.True(t, found, "the build holds pt150's table lock")
			var terminated bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_terminate_backend($1)`, holder.PID).Scan(&terminated))
			require.True(t, terminated)
		})
		release()

		assert.Equal(t, executor.CodeInvariantViolation, executor.OutcomeCode(err))
		assert.ErrorIs(t, err, dbconn.ErrTableLockLost)
		lost, ok := errors.AsType[*executor.PartitionedIndexLockLostError](err)
		require.True(t, ok, "the leftovers are typed: %v", err)
		require.Error(t, lost.Step, "the lost lock stopped the eu build")
		assert.NoError(t, lost.ReadBack)
		require.Len(t, lost.Leftovers, 2, "%+v", lost.Leftovers)
		parent, eu := lost.Leftovers[0], lost.Leftovers[1]
		assert.Equal(t, "pt150_b_region_uq", parent.Index)
		assert.Equal(t, "pt150", parent.Table)
		assert.True(t, parent.Partitioned)
		assert.Equal(t, "DROP INDEX "+pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize(), parent.Drop)
		assert.Equal(t, leaf, eu.Index)
		assert.Equal(t, "pt150_eu", eu.Table)
		assert.False(t, eu.Partitioned)
		assert.Equal(t, "DROP INDEX CONCURRENTLY "+pgx.Identifier{f.schema, leaf}.Sanitize(), eu.Drop)
		requireCleanupField(t, v, executor.CodeInvariantViolation, f.schema, []verdict.PartitionedIndexLeftover{
			{Index: pgx.Identifier{f.schema, leaf}.Sanitize(), Table: pgx.Identifier{f.schema, "pt150_eu"}.Sanitize(), Drop: eu.Drop},
		})

		// Nothing was dropped without the lock: both are still there, and
		// the drops the error names remove them.
		_, parentStays := f.indexesOn(t, "pt150")["pt150_b_region_uq"]
		assert.True(t, parentStays)
		_, leafStays := f.indexesOn(t, "pt150_eu")[leaf]
		assert.True(t, leafStays)
		f.exec(t, "%s", eu.Drop)
		f.exec(t, "%s", parent.Drop)
		assert.Zero(t, f.indexCount(t, "pt150"))
		assert.Zero(t, f.indexCount(t, "pt150_eu"))
	})
}

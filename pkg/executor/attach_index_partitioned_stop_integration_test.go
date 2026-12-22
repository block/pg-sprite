package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// These tests stop the online attach of a partitioned table while its index
// step builds the parent's unique index on that table, and check what the
// stop leaves. The table's ON ONLY index is invalid while the build runs,
// yet PostgreSQL clones it, valid and unique, onto every partition created
// under the table, so the attach drops it after a stop, as the partitioned
// index build does.

// pt150WithSa is pt150, list-partitioned by region with a unique index on
// (b, region) that backs no constraint, and pt150_sa, the table to attach
// for 'sa', itself partitioned by range of b into pt150_sa_low and
// pt150_sa_high, with 200 rows whose b is distinct and no index anywhere in
// its tree. pt150_sa_low has the lower OID, so the index step builds its
// index first.
const pt150WithSa = `
	CREATE TABLE %[1]s.pt150 (
		id bigint NOT NULL,
		region text NOT NULL,
		b int NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.pt150_eu PARTITION OF %[1]s.pt150
		FOR VALUES IN ('eu');
	CREATE UNIQUE INDEX pt150_b_region_uq ON %[1]s.pt150 (b, region);
	CREATE TABLE %[1]s.pt150_sa (
		id bigint NOT NULL,
		region text NOT NULL,
		b int NOT NULL
	) PARTITION BY RANGE (b);
	CREATE TABLE %[1]s.pt150_sa_low PARTITION OF %[1]s.pt150_sa
		FOR VALUES FROM (MINVALUE) TO (100);
	CREATE TABLE %[1]s.pt150_sa_high PARTITION OF %[1]s.pt150_sa
		FOR VALUES FROM (100) TO (1000);
	INSERT INTO %[1]s.pt150_sa SELECT g, 'sa', g FROM generate_series(1, 200) g`

const attachPt150SaOnline = `ALTER TABLE %[1]s.pt150
	ATTACH PARTITION pt150_sa
	FOR VALUES IN ('sa')`

// pt150SaIndexes are the names the index step derives for pt150_sa's ON ONLY
// index and for the index of pt150_sa_low, the leaf it builds first.
type pt150SaIndexes struct {
	table string
	leaf  string
}

func (f attachProofFixture) pt150Sa(t *testing.T) pt150SaIndexes {
	t.Helper()
	f.exec(t, pt150WithSa)
	table := derivedPartitionIndexName("pt150_b_region_uq", f.parentOIDOf(t, "pt150_sa"))
	return pt150SaIndexes{table: table, leaf: derivedPartitionIndexName(table, f.parentOIDOf(t, "pt150_sa_low"))}
}

// stop runs stop on the stalled attach and returns how long the attach took
// to return after it, and its outcome.
func (s stalledAttach) stop(t *testing.T, stop func()) (time.Duration, attachOutcome) {
	t.Helper()
	stopped := time.Now()
	stop()
	select {
	case out := <-s.done:
		return time.Since(stopped), out
	case <-time.After(time.Minute):
		require.FailNow(t, "the stopped attach did not return")
		return 0, attachOutcome{}
	}
}

// requireTableIndexDroppedThenRerunAttaches asserts what a stopped attach
// leaves on pt150_sa and that the rerun finishes: no ON ONLY index on the
// table, pt150_sa_low's invalid index kept for the rerun, the table not
// attached, and a partition created under the table afterwards inheriting
// no index, so it takes the same key twice, as the declared schema allows.
// Once those rows are gone and the snapshot released, the same statement
// attaches the table with the index valid across its tree.
func requireTableIndexDroppedThenRerunAttaches(t *testing.T, f attachProofFixture, s stalledAttach, ix pt150SaIndexes) {
	t.Helper()
	assert.Empty(t, f.tableIndexes(t, "pt150_sa"), "the table's ON ONLY index is dropped")
	_, leafStays := f.tableIndexes(t, "pt150_sa_low")[ix.leaf]
	assert.True(t, leafStays, "the leaf's invalid index stays for the rerun")
	assert.False(t, f.indexValid(t, ix.leaf))
	assert.Empty(t, f.partitionBound(t, "pt150_sa"), "the table is not attached")

	f.exec(t, `CREATE TABLE %[1]s.pt150_sa_top PARTITION OF %[1]s.pt150_sa
		FOR VALUES FROM (1000) TO (MAXVALUE)`)
	assert.Empty(t, f.tableIndexes(t, "pt150_sa_top"), "the new partition inherits no index")
	f.exec(t, `INSERT INTO %[1]s.pt150_sa (id, region, b) VALUES (1000, 'sa', 5000)`)
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.pt150_sa (id, region, b) VALUES (1001, 'sa', 5000)`, f.schema))
	assert.NoError(t, err, "the new partition takes a key twice")
	f.exec(t, `DELETE FROM %[1]s.pt150_sa WHERE b = 5000`)

	s.release()
	rep, err := f.attachOnlineTo(t, "pt150", f.pool, attachPt150SaOnline, attachFlowOptions, RunStep{})
	require.NoError(t, err)
	assert.True(t, rep.Attached)
	assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepIndex, Name: "pt150_b_region_uq", Action: "built"})
	assert.Equal(t, "FOR VALUES IN ('sa')", f.partitionBound(t, "pt150_sa"))
	assert.True(t, f.indexValid(t, ix.table), "the rerun created the table's index again and finished it")
}

// requireAttachCancel asserts out is the attach's error after a stop of the
// index step's partitioned build, coded code, and returns its typed form.
func requireAttachCancel(t *testing.T, out attachOutcome, code Code) *PartitionedIndexCancelError {
	t.Helper()
	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](out.err)
	require.True(t, ok, "the stopped attach reports what its cleanup removed and left: %v", out.err)
	assert.Equal(t, code, OutcomeCode(out.err))
	return cancelled
}

// The attach of pt150_sa into pt150 is stopped while its index step builds
// pt150_sa_low's index for the parent's unique index: by the caller, by a
// host's Tracker.CancelBuild, and by an operator's pg_cancel_backend. The
// table's ON ONLY index had nothing attached under it yet, so after each
// stop the attach drops it, keeps the leaf's invalid index for the rerun,
// and reports the stop's own code; the rerun then attaches the table.
func TestAttachPartitionOnlineDropsTheTablesUniqueIndexWhenItsBuildIsStopped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("by the caller", func(t *testing.T) {
			f := newFixture(t)
			ix := f.pt150Sa(t)
			s := f.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", ix.leaf)

			_, out := s.stop(t, s.cancel)

			cancelled := requireAttachCancel(t, out, CodeCancelledByCaller)
			assert.ErrorIs(t, out.err, context.Canceled, "the caller's cancel is never masked")
			assert.Equal(t, []string{pgx.Identifier{f.schema, ix.table}.Sanitize()}, cancelled.Removed)
			assert.Empty(t, cancelled.Remaining)
			requireTableIndexDroppedThenRerunAttaches(t, f, s, ix)
		})

		t.Run("by Tracker.CancelBuild", func(t *testing.T) {
			f := newFixture(t)
			ix := f.pt150Sa(t)
			s := f.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", ix.leaf)

			_, out := s.stop(t, func() { require.NoError(t, s.tracker.CancelBuild(t.Context())) })

			cancelled := requireAttachCancel(t, out, CodeCancelledExternally)
			assert.ErrorIs(t, out.err, ErrCancelledExternally)
			assert.NotErrorIs(t, out.err, context.Canceled, "the caller's context never ended")
			assert.Equal(t, []string{pgx.Identifier{f.schema, ix.table}.Sanitize()}, cancelled.Removed)
			assert.Empty(t, cancelled.Remaining)
			requireTableIndexDroppedThenRerunAttaches(t, f, s, ix)
		})

		t.Run("by pg_cancel_backend", func(t *testing.T) {
			f := newFixture(t)
			ix := f.pt150Sa(t)
			s := f.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", ix.leaf)
			leafOID := f.parentOIDOf(t, "pt150_sa_low")

			_, out := s.stop(t, func() {
				var signalled bool
				require.NoError(t, f.pool.QueryRow(t.Context(), `
					SELECT pg_cancel_backend(pid) FROM pg_stat_progress_create_index
					 WHERE relid = $1`, leafOID).Scan(&signalled))
				require.True(t, signalled, "the build's backend accepts the cancel")
			})

			cancelled := requireAttachCancel(t, out, CodeCancelledExternally)
			assert.ErrorIs(t, out.err, ErrCancelledExternally)
			assert.Equal(t, []string{pgx.Identifier{f.schema, ix.table}.Sanitize()}, cancelled.Removed)
			assert.Empty(t, cancelled.Remaining)
			requireTableIndexDroppedThenRerunAttaches(t, f, s, ix)
		})
	})
}

// pt150_sa_high holds b = 150 twice, so the index step's build of the
// parent's unique index stops on its rows after pt150_sa_low's index is
// built and attached. The attach's cleanup unwinds that build on the
// cleanup context, under the attach's table lock: the table's ON ONLY index
// goes with pt150_sa_low's index attached under it, and so does the failed
// build's invalid index on pt150_sa_high, so no partition created under the
// table later inherits a unique index the declared schema does not have.
func TestAttachPartitionOnlineUnwindsTheTablesUniqueIndexOnDuplicateRows(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		ix := f.pt150Sa(t)
		f.exec(t, `INSERT INTO %[1]s.pt150_sa (id, region, b) VALUES (201, 'sa', 150)`)
		high := derivedPartitionIndexName(ix.table, f.parentOIDOf(t, "pt150_sa_high"))

		_, err := f.attachOnlineTo(t, "pt150", f.pool, attachPt150SaOnline, attachFlowOptions, RunStep{})

		assert.Equal(t, CodeDataFault, OutcomeCode(err))
		unwound, ok := errors.AsType[*PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		assert.Empty(t, unwound.Remaining, "%v", unwound.Unwind)
		assert.Equal(t, []string{pgx.Identifier{f.schema, ix.table}.Sanitize(), pgx.Identifier{f.schema, high}.Sanitize()}, unwound.Removed)
		for _, table := range []string{"pt150_sa", "pt150_sa_low", "pt150_sa_high"} {
			assert.Empty(t, f.tableIndexes(t, table), "%s keeps no index of the stopped build", table)
		}
		assert.Empty(t, f.partitionBound(t, "pt150_sa"), "the table is not attached")
	})
}

// Once the build waits for it, the transaction holding the snapshot also
// reads pt150_sa_high, so it holds a lock the drop of pt150_sa's ON ONLY
// index waits for: the drop locks the table's whole tree. (Read earlier,
// it would hold up the attach's own bound proof instead.) The run's pool
// waits a minute for a lock, longer than the cleanup's cap, so the cap ends
// the wait: the attach returns within the cap of the caller's cancel,
// leaves the index, and names it with the DROP INDEX an operator runs once
// the holder is gone.
func TestAttachPartitionOnlineIndexCleanupGivesWayToAHeldLock(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		ix := f.pt150Sa(t)
		slowLocks, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: f.url, LockTimeout: time.Minute})
		require.NoError(t, err)
		t.Cleanup(slowLocks.Close)
		slow := f
		slow.pool = slowLocks
		s := slow.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", ix.leaf)
		_, err = s.blocker.Exec(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.pt150_sa_high`, f.schema))
		require.NoError(t, err)

		elapsed, out := s.stop(t, s.cancel)

		cancelled := requireAttachCancel(t, out, CodeCancelledByCaller)
		// The cleanup's cap is five seconds; the rest of the bound is the
		// cancelled leaf build's own verdict and the interrupted
		// transaction's bounded rollback.
		assert.Less(t, elapsed, 12*time.Second, "the cleanup gives way within its cap, not the pool's minute-long lock_timeout")
		table := pgx.Identifier{f.schema, ix.table}.Sanitize()
		assert.Empty(t, cancelled.Removed)
		assert.Equal(t, []string{table}, cancelled.Remaining)
		require.Error(t, cancelled.Unwind)
		assert.ErrorIs(t, cancelled.Unwind, errCleanupBudgetSpent, "the cap, not a lock_timeout, ended the drop's wait")
		assert.Contains(t, out.err.Error(), "DROP INDEX "+table, "the error names the statement that removes the index")

		s.release()
		_, err = f.pool.Exec(t.Context(), "DROP INDEX "+table)
		require.NoError(t, err)
		assert.Empty(t, f.tableIndexes(t, "pt150_sa"))
	})
}

// While the attach builds pt150_sa_low's index, the session holding pt150's
// table lock is terminated. Once the lock's keepalive reports the loss, the
// leaf build is cancelled, and with no lock to exclude another run the
// attach drops nothing: pt150_sa's ON ONLY index and the leaf's invalid
// index stay, and the error, coded invariant-violation, names both as typed
// leftovers with the statement that removes each.
func TestAttachPartitionOnlineNamesWhatItsIndexStepLeftWhenItsLockSessionIsTerminated(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		ix := f.pt150Sa(t)
		s := f.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", ix.leaf)

		_, out := s.stop(t, func() {
			holder, found, err := dbconn.LookupTableLockHolder(t.Context(), f.pool, f.schema, "pt150")
			require.NoError(t, err)
			require.True(t, found, "the attach holds pt150's table lock")
			var terminated bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_terminate_backend($1)`, holder.PID).Scan(&terminated))
			require.True(t, terminated)
		})
		s.release()

		assert.Equal(t, CodeInvariantViolation, OutcomeCode(out.err))
		assert.ErrorIs(t, out.err, dbconn.ErrTableLockLost)
		lost, ok := errors.AsType[*PartitionedIndexLockLostError](out.err)
		require.True(t, ok, "the leftovers are typed: %v", out.err)
		assert.NoError(t, lost.ReadBack)
		assert.Equal(t, []PartitionedIndexLeftover{
			{Schema: f.schema, Index: ix.table, Table: "pt150_sa", OID: f.tableIndexes(t, "pt150_sa")[ix.table].oid, Partitioned: true,
				Drop: "DROP INDEX " + pgx.Identifier{f.schema, ix.table}.Sanitize()},
			{Schema: f.schema, Index: ix.leaf, Table: "pt150_sa_low", OID: f.tableIndexes(t, "pt150_sa_low")[ix.leaf].oid,
				Drop: "DROP INDEX CONCURRENTLY " + pgx.Identifier{f.schema, ix.leaf}.Sanitize()},
		}, lost.Leftovers, "nothing was dropped without the lock: both indexes are still there, read back by OID")

		for _, l := range lost.Leftovers {
			_, err := f.pool.Exec(t.Context(), l.Drop)
			require.NoError(t, err)
		}
		assert.Empty(t, f.tableIndexes(t, "pt150_sa"))
		assert.Empty(t, f.tableIndexes(t, "pt150_sa_low"))
	})
}

// pt150WithSaNonUnique is pt150WithSa with a plain index on (b, region) in
// place of the unique one.
const pt150WithSaNonUnique = `
	CREATE TABLE %[1]s.pt150 (
		id bigint NOT NULL,
		region text NOT NULL,
		b int NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.pt150_eu PARTITION OF %[1]s.pt150
		FOR VALUES IN ('eu');
	CREATE INDEX pt150_b_region_ix ON %[1]s.pt150 (b, region);
	CREATE TABLE %[1]s.pt150_sa (
		id bigint NOT NULL,
		region text NOT NULL,
		b int NOT NULL
	) PARTITION BY RANGE (b);
	CREATE TABLE %[1]s.pt150_sa_low PARTITION OF %[1]s.pt150_sa
		FOR VALUES FROM (MINVALUE) TO (100);
	CREATE TABLE %[1]s.pt150_sa_high PARTITION OF %[1]s.pt150_sa
		FOR VALUES FROM (100) TO (1000);
	INSERT INTO %[1]s.pt150_sa SELECT g, 'sa', g FROM generate_series(1, 200) g`

// A plain index's ON ONLY index on the table imposes nothing on a partition
// created under it later, so a stopped index step keeps it for the rerun
// and drops nothing. The attach is still coded by the caller's stop, with
// the typed cancel error naming nothing removed, and the rerun attaches the
// table.
func TestAttachPartitionOnlineKeepsANonUniqueIndexWhenItsBuildIsStopped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, pt150WithSaNonUnique)
		table := derivedPartitionIndexName("pt150_b_region_ix", f.parentOIDOf(t, "pt150_sa"))
		leaf := derivedPartitionIndexName(table, f.parentOIDOf(t, "pt150_sa_low"))
		s := f.stallAttachIndexBuild(t, "pt150", attachPt150SaOnline, "pt150_sa_low", leaf)

		_, out := s.stop(t, s.cancel)

		cancelled := requireAttachCancel(t, out, CodeCancelledByCaller)
		assert.Empty(t, cancelled.Removed)
		assert.Empty(t, cancelled.Remaining)
		assert.Contains(t, f.tableIndexes(t, "pt150_sa"), table, "the table's ON ONLY index stays for the rerun")
		assert.Empty(t, f.partitionBound(t, "pt150_sa"), "the table is not attached")

		s.release()
		rep, err := f.attachOnlineTo(t, "pt150", f.pool, attachPt150SaOnline, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, "FOR VALUES IN ('sa')", f.partitionBound(t, "pt150_sa"))
	})
}

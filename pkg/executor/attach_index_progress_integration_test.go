package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests run the online attach's index step as step 1 of a tracked
// run, and stop one of its concurrent builds from the tracker, the way a
// host stops an hours-long build it no longer wants.

// eventsPlainIndexParent is a range-partitioned table with one plain index
// and no key, and events_2027, a table with its columns and none of its
// indexes, whose rows fit the 2027 bound.
const eventsPlainIndexParent = `
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		day date NOT NULL
	) PARTITION BY RANGE (day);
	CREATE INDEX events_id_idx ON %[1]s.events (id);
	CREATE TABLE %[1]s.events_2027 (
		id bigint NOT NULL,
		day date NOT NULL
	);
	INSERT INTO %[1]s.events_2027 VALUES (1, '2027-02-01'), (2, '2027-08-01')`

const attachEvents2027Online = `ALTER TABLE %[1]s.events
	ATTACH PARTITION events_2027
	FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

// waitingForOldSnapshots is the phase pg_stat_progress_create_index reports
// while a concurrent build waits for every transaction holding an older
// snapshot to end.
const waitingForOldSnapshots = "waiting for old snapshots"

// stalledAttach is an online attach whose first concurrent index build is
// parked in its wait for older snapshots.
type stalledAttach struct {
	tracker *progress.Tracker
	// blocker is the transaction the build waits for; a test that reads a
	// table in it holds that table's ACCESS SHARE lock too, until release.
	blocker pgx.Tx
	// release ends the transaction the build waits for.
	release func()
	// cancel ends the run's context, as its caller does.
	cancel context.CancelFunc
	done   <-chan attachOutcome
}

type attachOutcome struct {
	rep AttachPartitionReport
	err error
}

// stallAttachIndexBuild starts the online attach of sql under parent as step
// 1 of a tracked run, while a REPEATABLE READ transaction holds a snapshot
// taken before the run. The transaction locks no table, so every step before
// the index step runs, and the first concurrent build the index step starts
// waits for it in its last phase, after the build's invalid index is in the
// catalog. It returns once the tracker reports that build in that phase and
// the index named index is on table, so a cancel leaves the index behind.
func (f attachProofFixture) stallAttachIndexBuild(t *testing.T, parent, sql, table, index string) stalledAttach {
	t.Helper()
	blocker, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var one int
	require.NoError(t, blocker.QueryRow(t.Context(), "SELECT 1").Scan(&one))
	released := false
	release := func() {
		if !released {
			released = true
			require.NoError(t, blocker.Rollback(context.WithoutCancel(t.Context())))
		}
	}
	t.Cleanup(release)

	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, parent, preflight.NoSizeLimit)
	require.NoError(t, err)
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	tracker.Start(1, progress.OperationBrief)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan attachOutcome, 1)
	go func() {
		rep, err := AttachPartitionOnlineAsStep(ctx, dbconn.Config{URL: f.url}, f.pool, pt, fmt.Sprintf(sql, f.schema),
			attachFlowOptions, RunStep{Tracker: tracker, Step: 1})
		done <- attachOutcome{rep: rep, err: err}
	}()
	require.Eventually(t, func() bool {
		snap, err := tracker.Progress(t.Context())
		if err != nil || snap.Detail.ServerPhase != waitingForOldSnapshots {
			return false
		}
		_, built := f.tableIndexes(t, table)[index]
		return built
	}, time.Minute, 20*time.Millisecond, "the attach's index build must reach its wait for older snapshots")
	return stalledAttach{tracker: tracker, blocker: blocker, release: release, cancel: cancel, done: done}
}

// indexValid reads whether the index on the fixture's schema is valid.
func (f attachProofFixture) indexValid(t *testing.T, index string) bool {
	t.Helper()
	var valid bool
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT indisvalid FROM pg_catalog.pg_index WHERE indexrelid = $1::regclass",
		pgx.Identifier{f.schema, index}.Sanitize()).Scan(&valid))
	return valid
}

// requireCancelledThroughTheTracker cancels the stalled build from the
// tracker and asserts the documented outcome: the run fails with
// ErrCancelledExternally inside the *InvalidIndexError the build leaves,
// coded invalid-index-own-leftover, the table not attached, and the
// tracker no longer holding a build to signal.
func (f attachProofFixture) requireCancelledThroughTheTracker(t *testing.T, s stalledAttach, table, index string) AttachPartitionReport {
	t.Helper()
	require.NoError(t, s.tracker.CancelBuild(t.Context()))
	var out attachOutcome
	select {
	case out = <-s.done:
	case <-time.After(time.Minute):
		t.Fatal("the cancelled attach did not return")
	}
	require.ErrorIs(t, out.err, ErrCancelledExternally)
	assert.NotErrorIs(t, out.err, ErrCancelledByCaller)
	var invalidErr *InvalidIndexError
	require.ErrorAs(t, out.err, &invalidErr)
	assert.Equal(t, CodeInvalidIndexOwnLeftover, OutcomeCode(out.err))
	assert.False(t, CodeInvalidIndexOwnLeftover.Permanent(), "a rerun removes the leftover and builds again")
	assert.False(t, f.indexValid(t, index), "the cancelled build leaves its index invalid")
	assert.Empty(t, f.partitionBound(t, table), "the table is not attached")
	require.ErrorIs(t, s.tracker.CancelBuild(t.Context()), progress.ErrNoActiveBuild,
		"once the build has returned the tracker must not signal its backend again")
	for _, step := range out.rep.Steps {
		assert.NotEqual(t, AttachPartitionStepIndex, step.Kind, "the index step finished no index: %+v", out.rep.Steps)
	}
	return out.rep
}

// The index step's concurrent build of a plain index of the parent is
// visible on the run's tracker while it runs, as the step's statement with
// the server's progress of the build, and Tracker.CancelBuild stops it. A
// rerun removes the invalid index the cancel left and builds it again.
func TestAttachPartitionOnlineReportsAndCancelsAPlainIndexBuildOnTheTracker(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsPlainIndexParent)
		table := f.standalone(t, "events_2027")
		index := derivedPartitionIndexName("events_id_idx", table.oid)
		var parentDef string
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT pg_catalog.pg_get_indexdef($1::regclass)",
			pgx.Identifier{f.schema, "events_id_idx"}.Sanitize()).Scan(&parentDef))
		buildSQL, err := statement.PartitionIndex(parentDef, f.schema, "events_2027", index, statement.PartitionIndexConcurrently)
		require.NoError(t, err)

		s := f.stallAttachIndexBuild(t, "events", attachEvents2027Online, "events_2027", index)
		snap, err := s.tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, snap.Step)
		assert.Equal(t, progress.OperationConcurrentIndex, snap.Detail.Operation)
		assert.Equal(t, buildSQL, snap.Detail.Statement)
		require.NotNil(t, snap.Detail.Work, "the server's progress of the build")

		f.requireCancelledThroughTheTracker(t, s, "events_2027", index)

		s.release()
		rep, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepIndex, Name: "events_id_idx", Action: "built"})
		assert.True(t, f.indexValid(t, index))
	})
}

// The parent's primary key reaches the table through the partitioned key
// build's leaf step, whose concurrent unique build is the run's to observe
// and stop in the same way.
func TestAttachPartitionOnlineReportsAndCancelsAKeyIndexBuildOnTheTracker(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		table := f.standalone(t, "orders_2027")
		index := derivedPartitionIndexName("orders_pkey", table.oid)
		buildSQL := leafKeyIndexSQL(partitionedKeySpec{kind: partitionedPrimaryKey, name: "orders_pkey", columns: []string{"id", "day"}}, table, index)

		s := f.stallAttachIndexBuild(t, "orders", attachOrders2027Online, "orders_2027", index)
		snap, err := s.tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, snap.Step)
		assert.Equal(t, progress.OperationConcurrentIndex, snap.Detail.Operation)
		assert.Equal(t, buildSQL, snap.Detail.Statement)
		require.NotNil(t, snap.Detail.Work, "the server's progress of the build")

		rep := f.requireCancelledThroughTheTracker(t, s, "orders_2027", index)
		assert.Equal(t, AttachPartitionStepBoundProof, rep.Steps[0].Kind, "what earlier steps gave the table is reported: %+v", rep.Steps)
		assert.Empty(t, f.proofConstraints(t, "orders_default"), "the DEFAULT partition's proof was never added")

		s.release()
		again, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, again.Attached)
		assert.Contains(t, again.Steps, AttachPartitionStep{Kind: AttachPartitionStepIndex, Name: "orders_pkey", Action: "keyed"})
		assert.Contains(t, again.Steps, AttachPartitionStep{Kind: AttachPartitionStepIndex, Name: "orders_region_idx", Action: "built"})
		assert.True(t, f.indexValid(t, index))
	})
}

// A refusal of the index step reaches the run's caller as a code, whichever
// step decides it: the attach's own index step for a parent key it cannot
// give the table, and the partitioned key build's leaf step for a table
// whose own key conflicts with the parent's. Neither builds anything, and
// both are permanent: a rerun meets the same catalog.
func TestAttachPartitionOnlineCodesTheIndexStepsRefusals(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		// The leaf key step builds a plain unique index, checked at once, so
		// a DEFERRABLE key of the parent is one the attach cannot give.
		t.Run("a DEFERRABLE key of the parent", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.rooms (
					room integer NOT NULL,
					day date NOT NULL,
					CONSTRAINT rooms_room_day_key UNIQUE (room, day) DEFERRABLE
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.rooms_2027 (
					room integer NOT NULL,
					day date NOT NULL
				)`)

			_, err := f.attachOnlineTo(t, "rooms", f.pool, `ALTER TABLE %[1]s.rooms
				ATTACH PARTITION rooms_2027
				FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, attachFlowOptions, RunStep{})
			require.Error(t, err)
			assert.Equal(t, CodeAttachPartitionIndexUnsupported, OutcomeCode(err))
			assert.True(t, OutcomeCode(err).Permanent())
			assert.Empty(t, f.tableIndexes(t, "rooms_2027"))
		})

		// The table's UNIQUE constraint on the key's columns is not the
		// parent's PRIMARY KEY, and the attach would have the parent adopt
		// one or the other by chance, so the leaf key step adds nothing.
		t.Run("a key of the table that conflicts with the parent's", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.events (
					id bigint NOT NULL,
					day date NOT NULL,
					CONSTRAINT events_pkey PRIMARY KEY (id, day)
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.events_2027 (
					id bigint NOT NULL,
					day date NOT NULL,
					CONSTRAINT events_2027_id_day_key UNIQUE (id, day)
				)`)
			before := f.tableIndexes(t, "events_2027")

			_, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
			require.ErrorIs(t, err, ErrPartitionedKeyConflict)
			assert.Equal(t, CodePartitionedKeyConflict, OutcomeCode(err))
			assert.True(t, OutcomeCode(err).Permanent())
			assert.Equal(t, before, f.tableIndexes(t, "events_2027"), "nothing was built")
		})
	})
}

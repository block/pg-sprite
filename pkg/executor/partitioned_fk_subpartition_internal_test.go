package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// subPartitionedEvents creates accounts and an events table whose March
// partition is partitioned again by half-month, and whose second half is
// partitioned again by week, with rows that all reference an account:
//
//	events
//	├── events_2026_01, events_2026_02            (leaves)
//	└── events_2026_03                            (partitioned)
//	    ├── events_2026_03_a                      (leaf)
//	    └── events_2026_03_b                      (partitioned)
//	        ├── events_2026_03_b1, events_2026_03_b2   (leaves)
func (f partitionedFKFixture) subPartitionedEvents(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.accounts (
		    id bigint PRIMARY KEY
		)`)
	f.exec(t, `INSERT INTO %[1]s.accounts (id) SELECT g FROM generate_series(1, 100) g`)
	f.exec(t, `
		CREATE TABLE %[1]s.events (
		    id         bigint      NOT NULL,
		    account_id bigint,
		    created_at timestamptz NOT NULL
		) PARTITION BY RANGE (created_at)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_01 PARTITION OF %[1]s.events
		    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_02 PARTITION OF %[1]s.events
		    FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_03 PARTITION OF %[1]s.events
		    FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')
		    PARTITION BY RANGE (created_at)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_03_a PARTITION OF %[1]s.events_2026_03
		    FOR VALUES FROM ('2026-03-01') TO ('2026-03-16')`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_03_b PARTITION OF %[1]s.events_2026_03
		    FOR VALUES FROM ('2026-03-16') TO ('2026-04-01')
		    PARTITION BY RANGE (created_at)`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_03_b1 PARTITION OF %[1]s.events_2026_03_b
		    FOR VALUES FROM ('2026-03-16') TO ('2026-03-24')`)
	f.exec(t, `
		CREATE TABLE %[1]s.events_2026_03_b2 PARTITION OF %[1]s.events_2026_03_b
		    FOR VALUES FROM ('2026-03-24') TO ('2026-04-01')`)
	f.exec(t, `
		INSERT INTO %[1]s.events (id, account_id, created_at)
		SELECT g, 1 + mod(g, 100), '2026-01-01'::timestamptz + mod(g, 90) * interval '1 day'
		  FROM generate_series(1, 3000) g`)
}

// fkChain maps each table to the table whose foreign key adopted its own,
// read from pg_constraint.conparentid; the root maps to "". It also checks
// every table has exactly one foreign key, validated.
func (f partitionedFKFixture) fkChain(t *testing.T, tables ...string) map[string]string {
	t.Helper()
	byOID := map[uint32]string{}
	rows := map[string]fkRow{}
	for _, table := range tables {
		got := f.foreignKeys(t, table)
		require.Len(t, got, 1, "table %s has one foreign key", table)
		for _, k := range got {
			rows[table] = k
			byOID[k.oid] = table
			assert.True(t, k.validated, "the foreign key of %s is validated", table)
		}
	}
	chain := map[string]string{}
	for table, k := range rows {
		chain[table] = byOID[k.parentOID]
	}
	return chain
}

// A foreign key on a tree with partitioned partitions at two depths runs
// bottom up: every leaf gets the foreign key NOT VALID and then validated,
// then events_2026_03_b's ADD FOREIGN KEY adopts its weeks', then
// events_2026_03's adopts events_2026_03_a's and events_2026_03_b's, then the
// parent's adopts its three direct partitions'. No ADD FOREIGN KEY creates or
// validates one, so every leaf keeps the OID its leaf step reported. The
// partitioned partitions are reported deepest first, as adopted.
func TestAddPartitionedForeignKeyThroughSubPartitionedPartitions(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)

		rep, err := f.add(t, addEventsAccountFK)

		require.NoError(t, err)
		assert.True(t, rep.ParentAdded)
		assert.Equal(t, 7, rep.Partitions, "every table below the parent, at every depth")
		assert.Equal(t, 1, rep.Passes)
		var order []string
		for _, l := range rep.Leaves {
			order = append(order, l.Table)
		}
		assert.Equal(t, []string{
			"events_2026_01", "events_2026_02", "events_2026_03_a", "events_2026_03_b1", "events_2026_03_b2",
			"events_2026_03_b", "events_2026_03",
		}, order, "leaves in tree order, then the partitioned partitions deepest first")
		assert.Equal(t, map[string]PartitionForeignKeyAction{
			"events_2026_01": PartitionForeignKeyAdded, "events_2026_02": PartitionForeignKeyAdded,
			"events_2026_03_a": PartitionForeignKeyAdded, "events_2026_03_b1": PartitionForeignKeyAdded, "events_2026_03_b2": PartitionForeignKeyAdded,
			"events_2026_03_b": PartitionForeignKeyAdopted, "events_2026_03": PartitionForeignKeyAdopted,
		}, partitionFKActions(rep))

		assert.Equal(t, map[string]string{
			"events":            "",
			"events_2026_01":    "events",
			"events_2026_02":    "events",
			"events_2026_03":    "events",
			"events_2026_03_a":  "events_2026_03",
			"events_2026_03_b":  "events_2026_03",
			"events_2026_03_b1": "events_2026_03_b",
			"events_2026_03_b2": "events_2026_03_b",
		}, f.fkChain(t, "events", "events_2026_01", "events_2026_02", "events_2026_03",
			"events_2026_03_a", "events_2026_03_b", "events_2026_03_b1", "events_2026_03_b2"))
		for _, l := range rep.Leaves {
			assert.Equal(t, l.ConstraintOID, f.foreignKeys(t, l.Table)[l.Constraint].oid,
				"partition %s keeps the foreign key its step reported", l.Table)
		}
		assert.Contains(t, f.foreignKeys(t, "events_2026_03"), derivedPartitionIndexName("events_account_fk", f.oid(t, "events_2026_03")),
			"a partitioned partition's foreign key takes the name a leaf's would")

		// A rerun finds the parent's foreign key adopted on its direct
		// partitions and reports it done; the weeks' are adopted one level
		// down, by events_2026_03_b's.
		again, err := f.add(t, addEventsAccountFK)
		require.NoError(t, err)
		assert.False(t, again.ParentAdded)
		assert.Equal(t, rep.ConstraintOID, again.ConstraintOID)
		assert.Empty(t, again.Leaves)

		_, err = f.pool.Exec(t.Context(), `INSERT INTO `+f.schema+`.events (id, account_id, created_at) VALUES (9001, 5000, '2026-03-20')`)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "got %v", err)
		assert.Equal(t, sqlstateForeignKeyViolation, pgErr.Code, "account 5000 does not exist, so the week partition's foreign key rejects the row")
	})
}

// A run stopped after a partitioned partition got its foreign key resumes
// from it: events_2026_03_b already has the requested foreign key, as an
// earlier run or an operator left it, so the rerun reports it found, leaves
// the weeks under it alone, and events_2026_03's ADD FOREIGN KEY adopts it
// as it adopts a leaf's.
func TestAddPartitionedForeignKeyResumesFromAKeyedSubPartition(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		f.exec(t, `
			ALTER TABLE %[1]s.events_2026_03_b
			    ADD CONSTRAINT events_2026_03_b_account_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`)
		before := f.foreignKeys(t, "events_2026_03_b")["events_2026_03_b_account_fk"]
		week := f.foreignKeys(t, "events_2026_03_b1")

		rep, err := f.add(t, addEventsAccountFK)

		require.NoError(t, err)
		actions := partitionFKActions(rep)
		assert.Equal(t, PartitionForeignKeyFound, actions["events_2026_03_b"])
		assert.NotContains(t, actions, "events_2026_03_b1", "a week under a keyed partition needs no step")
		assert.NotContains(t, actions, "events_2026_03_b2", "a week under a keyed partition needs no step")
		assert.Equal(t, PartitionForeignKeyAdopted, actions["events_2026_03"])
		assert.Equal(t, week, f.foreignKeys(t, "events_2026_03_b1"), "the week's foreign key is untouched")
		after := f.foreignKeys(t, "events_2026_03_b")["events_2026_03_b_account_fk"]
		assert.Equal(t, before.oid, after.oid, "the partition keeps its foreign key")
		assert.Equal(t, "events_2026_03", f.fkChain(t, "events_2026_03", "events_2026_03_b")["events_2026_03_b"])
	})
}

// A partitioned partition that already holds the name its foreign key would
// take, under a constraint that is not the requested foreign key, is refused
// while the build decides the tree, before any leaf is given the foreign key.
func TestAddPartitionedForeignKeyRefusesASubPartitionNameTakenFirst(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		name := derivedPartitionIndexName("events_account_fk", f.oid(t, "events_2026_03"))
		f.exec(t, `ALTER TABLE %[1]s.events_2026_03 ADD CONSTRAINT "`+name+`" CHECK (id > 0)`)

		rep, err := f.add(t, addEventsAccountFK)

		require.ErrorIs(t, err, ErrPartitionedForeignKeyNameTaken)
		assert.Empty(t, rep.Leaves)
		for _, table := range []string{"events", "events_2026_01", "events_2026_02", "events_2026_03_a", "events_2026_03_b1"} {
			assert.Empty(t, f.foreignKeys(t, table), "table %s got no foreign key", table)
		}
	})
}

// subPartitionedLeaves are the leaves of subPartitionedEvents' tree.
var subPartitionedLeaves = []string{"events_2026_01", "events_2026_02", "events_2026_03_a", "events_2026_03_b1", "events_2026_03_b2"}

// atStepWhen returns a run step whose tracker runs act once, at the first
// statement the build starts after ready reports true.
func atStepWhen(t *testing.T, ready func() bool, act func()) RunStep {
	t.Helper()
	tracker, err := progress.NewTracker(&fkHookClock{hook: func() bool {
		if !ready() {
			return false
		}
		act()
		return true
	}})
	require.NoError(t, err)
	tracker.Start(1, progress.OperationBrief)
	return RunStep{Tracker: tracker, Step: 1}
}

// hasValidatedFKs reports whether every table has a foreign key and every
// foreign key it has is validated.
func (f partitionedFKFixture) hasValidatedFKs(t *testing.T, tables ...string) bool {
	t.Helper()
	for _, table := range tables {
		fks := f.foreignKeys(t, table)
		if len(fks) == 0 {
			return false
		}
		for _, k := range fks {
			if !k.validated {
				return false
			}
		}
	}
	return true
}

// A partition created under a sub-partitioned partition after the pass
// listed the tree, and before that partition's step, has no foreign key, so
// the step adds nothing and the pass ends without the parent's step. The
// next pass gives the new partition the foreign key, and the steps above it
// adopt it.
func TestAddPartitionedForeignKeySettlesAPartitionCreatedUnderASubPartition(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		at := atStepWhen(t, func() bool { return f.hasValidatedFKs(t, subPartitionedLeaves...) }, func() {
			f.exec(t, `
				CREATE TABLE %[1]s.events_2026_03_b_default PARTITION OF %[1]s.events_2026_03_b
				    DEFAULT`)
		})

		rep, err := f.addAt(t, addEventsAccountFK, at)

		require.NoError(t, err)
		assert.Equal(t, 2, rep.Passes, "the first pass ends at events_2026_03_b's step")
		actions := partitionFKActions(rep)
		assert.Equal(t, PartitionForeignKeyAdded, actions["events_2026_03_b_default"])
		assert.Equal(t, PartitionForeignKeyAdopted, actions["events_2026_03_b"])
		assert.Equal(t, PartitionForeignKeyAdopted, actions["events_2026_03"])
		assert.Equal(t, map[string]string{
			"events":                   "",
			"events_2026_03":           "events",
			"events_2026_03_b":         "events_2026_03",
			"events_2026_03_b1":        "events_2026_03_b",
			"events_2026_03_b2":        "events_2026_03_b",
			"events_2026_03_b_default": "events_2026_03_b",
		}, f.fkChain(t, "events", "events_2026_03", "events_2026_03_b", "events_2026_03_b1", "events_2026_03_b2", "events_2026_03_b_default"))
	})
}

// A transaction that writes one week under events_2026_03_b and then the
// other deadlocks with events_2026_03_b's step while it locks that partition
// and the weeks under it: the step holds the first week's SHARE ROW
// EXCLUSIVE and waits for the second's behind the writer, and the writer's
// second write waits behind the step. The writer runs with a deadlock_timeout
// far above the server's, so the step's own check finds the cycle and cancels
// the step's LOCK TABLE. The step rolls back with this build's own retryable
// code, the writer commits, and a rerun gives the partition its foreign key.
func TestAddPartitionedForeignKeySubPartitionLockDeadlock(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		writer, err := pgx.ConnectConfig(t.Context(), f.pool.Config().ConnConfig.Copy())
		require.NoError(t, err)
		t.Cleanup(func() {
			if err := writer.Close(context.WithoutCancel(t.Context())); err != nil {
				t.Logf("close the writer: %v", err)
			}
		})
		var (
			wg       sync.WaitGroup
			writeErr error
		)
		at := atStepWhen(t, func() bool { return f.hasValidatedFKs(t, subPartitionedLeaves...) }, func() {
			_, err := writer.Exec(t.Context(), `BEGIN`)
			require.NoError(t, err)
			_, err = writer.Exec(t.Context(), `SET LOCAL deadlock_timeout = '1min'`)
			require.NoError(t, err)
			_, err = writer.Exec(t.Context(), fmt.Sprintf(`
				INSERT INTO %s.events_2026_03_b2 (id, account_id, created_at)
				VALUES (100000, 1, '2026-03-25')`, f.schema))
			require.NoError(t, err)
			writerPID := writer.PgConn().PID()
			wg.Go(func() {
				writeErr = writeOnceBlocked(t.Context(), f.pool, writer, writerPID, fmt.Sprintf(`
					INSERT INTO %s.events_2026_03_b1 (id, account_id, created_at)
					VALUES (100001, 1, '2026-03-17')`, f.schema))
			})
		})

		_, err = f.addAt(t, addEventsAccountFK, at)
		wg.Wait()

		require.ErrorIs(t, err, ErrPartitionedForeignKeyDeadlocked)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the server's error stays in the chain: %v", err)
		assert.Equal(t, sqlstateDeadlockDetected, pgErr.Code)
		assert.Equal(t, CodePartitionedForeignKeyDeadlocked, OutcomeCode(err))
		assert.False(t, OutcomeCode(err).Permanent(), "a rerun adopts every partition")
		require.NoError(t, writeErr, "the writer's second write goes ahead once the step rolls back")
		_, err = writer.Exec(t.Context(), `COMMIT`)
		require.NoError(t, err)
		assert.Empty(t, f.foreignKeys(t, "events_2026_03_b"), "the partition has no foreign key")
		assert.Empty(t, f.foreignKeys(t, "events"), "the parent has no foreign key")

		rep, err := f.add(t, addEventsAccountFK)

		require.NoError(t, err)
		assert.Equal(t, PartitionForeignKeyAdopted, partitionFKActions(rep)["events_2026_03_b"])
		assert.Equal(t, "events_2026_03_b", f.fkChain(t, "events_2026_03_b", "events_2026_03_b1")["events_2026_03_b1"])
	})
}

// events_2026_03_b's foreign key replaced by an identical one under another
// name after its own step, before events_2026_03's step, is not the one the
// run recorded, so events_2026_03's step refuses it before its ADD, and a
// rerun takes the replacement as that partition's foreign key.
func TestAddPartitionedForeignKeySubPartitionChangedAfterItsStep(t *testing.T) {
	withPartitionedFKServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFKFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		at := atStepWhen(t, func() bool { return f.hasValidatedFKs(t, "events_2026_03_b") }, func() {
			recorded := f.foreignKeys(t, "events_2026_03_b")
			require.Len(t, recorded, 1)
			for name := range recorded {
				f.exec(t, `ALTER TABLE %[1]s.events_2026_03_b DROP CONSTRAINT `+pgx.Identifier{name}.Sanitize())
			}
			f.exec(t, `
				ALTER TABLE %[1]s.events_2026_03_b
				    ADD CONSTRAINT b_other_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`)
		})

		_, err := f.addAt(t, addEventsAccountFK, at)

		require.ErrorIs(t, err, ErrPartitionedForeignKeyLeafChanged)
		assert.Equal(t, CodePartitionedForeignKeyLeafChanged, OutcomeCode(err))
		assert.False(t, OutcomeCode(err).Permanent(), "a rerun gets past the change")
		assert.Empty(t, f.foreignKeys(t, "events_2026_03"), "events_2026_03 has no foreign key")
		assert.Empty(t, f.foreignKeys(t, "events"), "the parent has no foreign key")

		rep, err := f.add(t, addEventsAccountFK)

		require.NoError(t, err)
		actions := partitionFKActions(rep)
		assert.Equal(t, PartitionForeignKeyFound, actions["events_2026_03_b"])
		assert.Equal(t, "b_other_fk", f.onlyFKName(t, "events_2026_03_b"))
		assert.Equal(t, "events_2026_03", f.fkChain(t, "events_2026_03", "events_2026_03_b")["events_2026_03_b"])
	})
}

// onlyFKName is the name of the one foreign key table has.
func (f partitionedFKFixture) onlyFKName(t *testing.T, table string) string {
	t.Helper()
	fks := f.foreignKeys(t, table)
	require.Len(t, fks, 1)
	for name := range fks {
		return name
	}
	return ""
}

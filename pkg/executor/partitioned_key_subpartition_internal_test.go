package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// subPartitionedEvents gives the fixture's events table a March partition
// partitioned again by half-month, whose second half is partitioned again by
// week, with rows in every leaf:
//
//	events
//	├── events_2026_01, events_2026_02            (leaves)
//	└── events_2026_03                            (partitioned)
//	    ├── events_2026_03_a                      (leaf)
//	    └── events_2026_03_b                      (partitioned)
//	        ├── events_2026_03_b1, events_2026_03_b2   (leaves)
func (f keyFixture) subPartitionedEvents(t *testing.T) {
	t.Helper()
	f.events(t)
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
		INSERT INTO %[1]s.events (id, created_at, payload)
		SELECT g, '2026-03-01'::timestamptz + mod(g, 31) * interval '1 day', 'p' || g
		  FROM generate_series(3001, 4000) g`)
}

// keyChain maps each table of the tree to the table whose key constraint
// adopted its own, read from pg_constraint.conparentid; the root maps to "".
// It also checks every table has exactly one key constraint, over a valid
// index, and no second index.
func (f keyFixture) keyChain(t *testing.T, tables ...string) map[string]string {
	t.Helper()
	byOID := map[uint32]string{}
	keys := map[string]keyConstraint{}
	for _, table := range tables {
		got := f.keyConstraints(t, table)
		require.Len(t, got, 1, "table %s has one key constraint", table)
		for _, c := range got {
			keys[table] = c
			byOID[c.oid] = table
			assert.True(t, c.indexValid, "the index of %s's key is valid", table)
		}
		assert.Len(t, f.indexes(t, table), 1, "table %s has no second index", table)
	}
	chain := map[string]string{}
	for table, c := range keys {
		chain[table] = byOID[c.parentOID]
	}
	return chain
}

// A key on a tree with partitioned partitions at two depths runs bottom up:
// every leaf's index is built concurrently and given the constraint, then
// events_2026_03_b's ADD CONSTRAINT adopts its weeks', then events_2026_03's
// adopts events_2026_03_a's and events_2026_03_b's, then the parent's adopts
// its three direct partitions'. No ADD CONSTRAINT builds an index, so every
// leaf keeps the index OID its leaf step reported. The sub-partitioned
// partitions are reported deepest first, as adopted.
func TestAddPartitionedKeyThroughSubPartitionedPartitions(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)

		rep, err := f.add(t, addEventsPrimaryKey)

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
		assert.Equal(t, map[string]PartitionKeyAction{
			"events_2026_01": PartitionKeyBuilt, "events_2026_02": PartitionKeyBuilt,
			"events_2026_03_a": PartitionKeyBuilt, "events_2026_03_b1": PartitionKeyBuilt, "events_2026_03_b2": PartitionKeyBuilt,
			"events_2026_03_b": PartitionKeyAdopted, "events_2026_03": PartitionKeyAdopted,
		}, leafActions(rep))

		assert.Equal(t, map[string]string{
			"events":            "",
			"events_2026_01":    "events",
			"events_2026_02":    "events",
			"events_2026_03":    "events",
			"events_2026_03_a":  "events_2026_03",
			"events_2026_03_b":  "events_2026_03",
			"events_2026_03_b1": "events_2026_03_b",
			"events_2026_03_b2": "events_2026_03_b",
		}, f.keyChain(t, "events", "events_2026_01", "events_2026_02", "events_2026_03",
			"events_2026_03_a", "events_2026_03_b", "events_2026_03_b1", "events_2026_03_b2"))
		for _, l := range rep.Leaves {
			got := f.keyConstraints(t, l.Table)[l.Constraint]
			assert.Equal(t, l.ConstraintOID, got.oid, "partition %s keeps the constraint its step reported", l.Table)
			assert.Equal(t, l.IndexOID, got.indexOID, "partition %s keeps the index its step reported", l.Table)
		}
		sub := f.keyConstraints(t, "events_2026_03")
		assert.Contains(t, sub, derivedPartitionIndexName("events_pkey", f.oid(t, "events_2026_03")),
			"a partitioned partition's constraint takes the name a leaf's would")
	})
}

// A run stopped after a partitioned partition got its key resumes from it:
// events_2026_03_b already has the requested key, as an earlier run or an
// operator left it, so the rerun reports it found, leaves the weeks under it
// alone, and adopts it into events_2026_03's constraint, whose ADD CONSTRAINT
// adopts it as it adopts a leaf's.
func TestAddPartitionedKeyResumesFromAKeyedSubPartition(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		f.exec(t, `ALTER TABLE %[1]s.events_2026_03_b ADD CONSTRAINT events_2026_03_b_pkey PRIMARY KEY (id, created_at)`)
		before := f.keyConstraints(t, "events_2026_03_b")["events_2026_03_b_pkey"]
		weekIndex := f.keyConstraints(t, "events_2026_03_b1")

		rep, err := f.add(t, addEventsPrimaryKey)

		require.NoError(t, err)
		actions := leafActions(rep)
		assert.Equal(t, PartitionKeyFound, actions["events_2026_03_b"])
		assert.NotContains(t, actions, "events_2026_03_b1", "a week under a keyed partition needs no step")
		assert.NotContains(t, actions, "events_2026_03_b2", "a week under a keyed partition needs no step")
		assert.Equal(t, PartitionKeyAdopted, actions["events_2026_03"])
		assert.Equal(t, weekIndex, f.keyConstraints(t, "events_2026_03_b1"), "the week's key is untouched")
		after := f.keyConstraints(t, "events_2026_03_b")["events_2026_03_b_pkey"]
		assert.Equal(t, before.oid, after.oid, "the partition keeps its constraint")
		assert.Equal(t, before.indexOID, after.indexOID, "the partition keeps its index")
		assert.Equal(t, "events_2026_03", f.keyChain(t, "events_2026_03", "events_2026_03_b")["events_2026_03_b"])
	})
}

// atWeeksKeyed returns a run step whose tracker runs act once, when both
// weeks under events_2026_03_b have their key constraint: every leaf step has
// run, and events_2026_03_b's step is about to start.
func (f keyFixture) atWeeksKeyed(t *testing.T, act func()) RunStep {
	t.Helper()
	tracker, err := progress.NewTracker(&hookClock{hook: func() bool {
		for _, week := range []string{"events_2026_03_b1", "events_2026_03_b2"} {
			if len(f.keyConstraints(t, week)) == 0 {
				return false
			}
		}
		act()
		return true
	}})
	require.NoError(t, err)
	tracker.Start(1, progress.OperationBrief)
	return RunStep{Tracker: tracker, Step: 1}
}

// A partition attached under a partitioned partition after the pass listed
// the tree has no key constraint, so that partition's ADD CONSTRAINT would
// build its index under the lock. Its step adds nothing and ends the pass;
// the next pass lists the new week, gives it the key, and the constraints
// above adopt it. The new week is a DEFAULT partition, which takes the steps
// a bounded one does, and a UNIQUE key takes the steps a primary key does.
func TestAddPartitionedKeySettlesAPartitionCreatedUnderASubPartitionMidRun(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		at := f.atWeeksKeyed(t, func() {
			f.exec(t, `
				CREATE TABLE %[1]s.events_2026_03_b3 PARTITION OF %[1]s.events_2026_03_b DEFAULT`)
		})

		rep, err := f.addAt(t, `ALTER TABLE %[1]s.events ADD CONSTRAINT events_key UNIQUE (id, created_at)`, at)

		require.NoError(t, err)
		assert.Equal(t, 2, rep.Passes, "the first pass ends at events_2026_03_b's step")
		assert.Equal(t, 8, rep.Partitions)
		actions := leafActions(rep)
		assert.Equal(t, PartitionKeyBuilt, actions["events_2026_03_b3"])
		assert.Equal(t, PartitionKeyAdopted, actions["events_2026_03_b"])
		assert.Equal(t, PartitionKeyAdopted, actions["events_2026_03"])
		chain := f.keyChain(t, "events", "events_2026_03", "events_2026_03_b",
			"events_2026_03_b1", "events_2026_03_b2", "events_2026_03_b3")
		assert.Equal(t, "events_2026_03_b", chain["events_2026_03_b3"])
		assert.Equal(t, "events_2026_03", chain["events_2026_03_b"])
		assert.Equal(t, "events", chain["events_2026_03"])
	})
}

// A partitioned partition's step names the partition, so a rename since the
// listing would leave the name meaning something else. The step proves the
// partition under its lock and refuses, adding no constraint.
func TestAddPartitionedKeyRefusesARenamedSubPartition(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		at := f.atWeeksKeyed(t, func() {
			f.exec(t, `ALTER TABLE %[1]s.events_2026_03_b RENAME TO events_2026_03_late`)
		})

		_, err := f.addAt(t, addEventsPrimaryKey, at)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.ErrorContains(t, err, "events_2026_03_b")
		assert.Empty(t, f.keyConstraints(t, "events_2026_03_late"), "the renamed partition got no constraint")
		assert.Empty(t, f.keyConstraints(t, "events_2026_03"), "the partition above it got no constraint")
	})
}

// A step proves the whole path from its partition up to the target, not only
// the partition's own parent. Here events_2026_03 is detached from events
// once the weeks under events_2026_03_b have their key and before
// events_2026_03_b's step runs. events_2026_03_b is still under
// events_2026_03, so a proof of its parent alone would pass and give it a
// constraint on a tree that is no longer the target's. The step locks and
// proves events_2026_03 first, finds it detached, and refuses before it
// changes anything.
func TestAddPartitionedKeyRefusesAStepWhoseAncestorWasDetached(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		at := f.atWeeksKeyed(t, func() {
			f.exec(t, `ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2026_03`)
		})

		_, err := f.addAt(t, addEventsPrimaryKey, at)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.ErrorContains(t, err, "events_2026_03")
		assert.Empty(t, f.keyConstraints(t, "events_2026_03_b"), "the detached tree's partition got no constraint")
		assert.Empty(t, f.keyConstraints(t, "events_2026_03"), "the detached partition got no constraint")
	})
}

// A partitioned partition's own constraint on the key's columns that is not
// the requested key, here a UNIQUE where a PRIMARY KEY is asked for, would
// leave adoption to chance, so the build refuses it while it reads the
// partitioned partitions, before any leaf is touched.
func TestAddPartitionedKeyRefusesAConflictingSubPartitionKeyFirst(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		f := newFixture(t)
		f.subPartitionedEvents(t)
		f.exec(t, `ALTER TABLE %[1]s.events_2026_03_b ADD CONSTRAINT events_2026_03_b_key UNIQUE (id, created_at)`)

		rep, err := f.add(t, addEventsPrimaryKey)

		require.ErrorIs(t, err, ErrPartitionedKeyConflict)
		assert.Empty(t, rep.Leaves)
		assert.False(t, rep.Changed)
		f.requireNothingCreated(t, "events", "events_2026_01", "events_2026_02", "events_2026_03", "events_2026_03_a")
	})
}

package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests attach a table under a parent that has an index or key the
// online attach cannot give it: an EXCLUDE constraint, a DEFERRABLE key, or
// a key whose index is more than a plain unique btree index on its columns.
// The index step would refuse it only after the bound proof and the NOT
// NULLs were added and validated; the attach reads it from the catalog and
// refuses it before it gives the table anything, and so does its dry run.

const attachRooms2027Online = `ALTER TABLE %[1]s.rooms
	ATTACH PARTITION rooms_2027
	FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

// requireIndexUnsupportedRefused is requireRefusedBeforeAnyStep for the
// attach of rooms_2027 to rooms under a parent index or key the index step
// cannot give the table.
func (f attachProofFixture) requireIndexUnsupportedRefused(t *testing.T) {
	t.Helper()
	err := f.requireRefusedBeforeAnyStep(t, "rooms", attachRooms2027Online, errAttachIndexUnsupported)
	assert.Equal(t, CodeAttachPartitionIndexUnsupported, OutcomeCode(err))
}

// requireRefusedBeforeAnyStep asserts that the run refuses sql, the attach
// of parent_2027 to parent, with want before any step, so the table and
// parent_2026 are as they were and the table is not attached, and that the
// dry run's admission refuses it alike, with the same outcome code. It
// returns the run's error.
func (f attachProofFixture) requireRefusedBeforeAnyStep(t *testing.T, parent, sql string, want error) error {
	t.Helper()
	table := parent + "_2027"
	watched := []string{table, parent + "_2026"}
	before := f.catalogOf(t, watched)

	rep, runErr := f.attachOnlineTo(t, parent, f.pool, sql, attachFlowOptions, RunStep{})
	require.ErrorIs(t, runErr, want)
	assert.Empty(t, rep.Steps, "nothing was added")
	assert.False(t, rep.Attached)
	assert.Empty(t, f.partitionBound(t, table), "not attached")
	// No bound proof, NOT NULL, CHECK, key, or index reached the table.
	assert.Equal(t, before, f.catalogOf(t, watched))

	_, admitErr := AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(sql, f.schema), true)
	require.ErrorIs(t, admitErr, want)
	assert.Equal(t, OutcomeCode(runErr), OutcomeCode(admitErr), "the dry run and the run refuse alike")
	return runErr
}

// The table's columns allow NULL and it carries no proof, so a run that went
// ahead would first prove the bound and set both columns NOT NULL.
func TestAttachPartitionOnlineRefusesAParentIndexItCannotGiveBeforeAnyStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		// A partitioned table takes an EXCLUDE constraint from PostgreSQL
		// 17, and the attach gives a table no EXCLUDE constraint.
		t.Run("an EXCLUDE constraint", func(t *testing.T) {
			f := newFixture(t)
			if major := f.serverMajor(t); major < 17 {
				t.Skipf("PostgreSQL %d refuses an EXCLUDE constraint on a partitioned table", major)
			}
			f.exec(t, `
				CREATE TABLE %[1]s.rooms (
					room integer NOT NULL,
					day date NOT NULL,
					CONSTRAINT rooms_no_double EXCLUDE USING btree (room WITH =, day WITH =)
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.rooms_2026 PARTITION OF %[1]s.rooms
					FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
				CREATE TABLE %[1]s.rooms_2027 (
					room integer,
					day date
				)`)
			f.requireIndexUnsupportedRefused(t)
		})

		// A DEFERRABLE key checks uniqueness only at commit, and the key
		// the attach builds is checked at once.
		t.Run("a DEFERRABLE key", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.rooms (
					room integer NOT NULL,
					day date NOT NULL,
					CONSTRAINT rooms_room_day_key UNIQUE (room, day) DEFERRABLE
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.rooms_2026 PARTITION OF %[1]s.rooms
					FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
				CREATE TABLE %[1]s.rooms_2027 (
					room integer,
					day date
				)`)
			f.requireIndexUnsupportedRefused(t)
		})

		// The key's index carries an INCLUDE column, and the attach builds
		// a key's index as a plain unique btree index on its columns only.
		t.Run("a key whose index has an INCLUDE column", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.rooms (
					room integer NOT NULL,
					day date NOT NULL,
					guest text,
					CONSTRAINT rooms_room_day_key UNIQUE (room, day) INCLUDE (guest)
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.rooms_2026 PARTITION OF %[1]s.rooms
					FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
				CREATE TABLE %[1]s.rooms_2027 (
					room integer,
					day date,
					guest text
				)`)
			f.requireIndexUnsupportedRefused(t)
		})
	})
}

// The index step gives a table no EXCLUDE constraint, even one a partitioned
// table to attach already has: unlike a key, the step never takes it as
// found. So the check before any step refuses it too, whatever the pairing.
func TestAttachPartitionOnlineRefusesAPartitionedTablesOwnExclusionConstraint(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 17 {
			t.Skipf("PostgreSQL %d refuses an EXCLUDE constraint on a partitioned table", major)
		}
		f.exec(t, `
			CREATE TABLE %[1]s.rooms (
				room integer NOT NULL,
				day date NOT NULL,
				CONSTRAINT rooms_no_double EXCLUDE USING btree (room WITH =, day WITH =)
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.rooms_2026 PARTITION OF %[1]s.rooms
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.rooms_2027 (
				room integer NOT NULL,
				day date NOT NULL,
				CONSTRAINT rooms_2027_no_double EXCLUDE USING btree (room WITH =, day WITH =)
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.rooms_2027_h1 PARTITION OF %[1]s.rooms_2027
				FOR VALUES FROM ('2027-01-01') TO ('2027-07-01')`)
		f.requireIndexUnsupportedRefused(t)
	})
}

// The online create makes its table LIKE the parent, so a parent key the
// attach cannot give that table is known before the table exists. The
// create refuses it then, and so does its dry run, so the refusal leaves no
// empty table under the name and adds nothing to the DEFAULT partition.
func TestCreatePartitionOnlineRefusesAParentKeyItCannotGiveBeforeCreatingTheTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		// A DEFERRABLE key checks uniqueness only at commit, and the key
		// the attach builds is checked at once.
		f.exec(t, `ALTER TABLE %[1]s.events
			ADD CONSTRAINT events_note_day_key UNIQUE (note, day, id) DEFERRABLE`)
		before := f.catalogOf(t, []string{"events_default"})

		_, err := AdmitCreatePartitionParent(t.Context(), f.pool, fmt.Sprintf(createEvents2027Online, f.schema), true)
		require.ErrorIs(t, err, errAttachIndexUnsupported)

		rep, err := f.createOnline(t, createEvents2027Online)
		require.ErrorIs(t, err, errAttachIndexUnsupported)
		assert.Equal(t, CodeAttachPartitionIndexUnsupported, OutcomeCode(err))
		assert.Empty(t, rep.Steps, "nothing was created or added")
		assert.False(t, f.tableExists(t, "events_2027"))
		assert.Equal(t, before, f.catalogOf(t, []string{"events_default"}))
	})
}

// A table to attach that is itself partitioned and already has the parent's
// DEFERRABLE key is not refused: the index step takes that key as found,
// without building one, and the attach adopts it. The check made before any
// step pairs the indexes as the step does, so it lets the table through, and
// the run attaches it.
func TestAttachPartitionOnlineTakesAPartitionedTablesOwnDeferrableKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.rooms (
				room integer NOT NULL,
				day date NOT NULL,
				CONSTRAINT rooms_room_day_key UNIQUE (room, day) DEFERRABLE
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.rooms_2026 PARTITION OF %[1]s.rooms
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.rooms_2027 (
				room integer NOT NULL,
				day date NOT NULL,
				CONSTRAINT rooms_2027_room_day_key UNIQUE (room, day) DEFERRABLE
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.rooms_2027_h1 PARTITION OF %[1]s.rooms_2027
				FOR VALUES FROM ('2027-01-01') TO ('2027-07-01')`)

		_, err := AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachRooms2027Online, f.schema), true)
		require.NoError(t, err)
		rep, err := f.attachOnlineTo(t, "rooms", f.pool, attachRooms2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepIndex, Name: "rooms_room_day_key", Action: "found"})
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", f.partitionBound(t, "rooms_2027"))
	})
}

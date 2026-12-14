package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online CREATE TABLE ... PARTITION OF ... DEFAULT: the
// table is created standalone and attached online as the parent's DEFAULT
// partition, with the proof the online attach of a DEFAULT partition renders
// from the other partitions' bounds.

const createEventsRestOnline = `CREATE TABLE %[1]s.events_rest
	PARTITION OF %[1]s.events
	DEFAULT`

// The events parent without its DEFAULT partition holds a row in
// events_2026. The online create makes events_rest the parent's DEFAULT
// partition, the one the plain statement makes: the catalog matches a
// partition the plain statement creates beside it, the table keeps no proof
// CHECK, and a row outside every bound, inserted through the parent, lands
// in it. A rerun finds the partition and changes nothing.
func TestCreatePartitionOnlineMakesTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `
			DROP TABLE %[1]s.events_default;
			INSERT INTO %[1]s.events (day, total, account_id) VALUES ('2026-03-01', 1, 10)`)

		rep, err := f.createOnline(t, createEventsRestOnline)
		require.NoError(t, err)
		require.NotEmpty(t, rep.Steps)
		assert.Equal(t, AttachPartitionStep{Kind: AttachPartitionStepTable, Name: "events_rest", Action: "created"}, rep.Steps[0])
		assert.True(t, rep.Attached)
		assert.Equal(t, "events_rest", rep.Table)
		assert.Equal(t, "DEFAULT", rep.Bound)
		assert.Equal(t, "DEFAULT", f.partitionBound(t, "events_rest"))
		assert.Empty(t, f.proofConstraints(t, "events_rest"))

		// The control: the plain statement, run on a bounded partition of the
		// same parent, gives it the catalog the online create gave its own.
		f.exec(t, `CREATE TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)
		assert.Equal(t, f.partitionCatalog(t, "events_2028"), f.partitionCatalog(t, "events_rest"))

		var landed string
		require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(`INSERT INTO %s.events (day, total, account_id)
			VALUES ('2031-05-01', 2, 10) RETURNING tableoid::regclass::text`, pgx.Identifier{f.schema}.Sanitize())).Scan(&landed))
		assert.Equal(t, f.schema+".events_rest", landed)

		again, err := f.createOnline(t, createEventsRestOnline)
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Equal(t, []AttachPartitionStep{{Kind: AttachPartitionStepTable, Name: "events_rest", Action: "found"}}, again.Steps)
	})
}

// A partitioned table has at most one DEFAULT partition, and events already
// has events_default. The online create of a second is refused before the
// table is created, whether or not the caller accepted a DEFAULT
// partition's write window, since a DEFAULT bound opens none; the dry run's
// reading of the parent refuses it the same way.
func TestCreatePartitionOnlineRefusesASecondDefaultPartitionBeforeCreatingTheTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		refusing := attachFlowOptions
		refusing.AcceptDefaultWriteWindow = false

		for _, o := range []AttachPartitionOptions{attachFlowOptions, refusing} {
			rep, err := f.createOnlineWith(t, createEventsRestOnline, o)
			require.ErrorIs(t, err, ErrAttachPartitionTable)
			assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
			assert.Empty(t, rep.Steps)
			assert.False(t, f.tableExists(t, "events_rest"))
		}

		create := fmt.Sprintf(createEventsRestOnline, f.schema)
		for _, accept := range []bool{true, false} {
			_, err := AdmitCreatePartitionParent(t.Context(), f.pool, create, accept)
			require.ErrorIs(t, err, ErrAttachPartitionTable)
		}
		assert.Equal(t, "DEFAULT", f.partitionBound(t, "events_default"))
	})
}

const attachEventsRestDefault = `ALTER TABLE %[1]s.events
	ATTACH PARTITION %[1]s.events_rest
	DEFAULT`

// events_rest was made the DEFAULT partition by an earlier run. Since then
// an interrupted DETACH PARTITION ... CONCURRENTLY has left events_2026
// detach-pending, marked in the catalog as other tests here do, so no
// DEFAULT proof can be rendered beside it. A rerun needs none: the same
// CREATE, and the ATTACH it runs, find the partition under the statement's
// DEFAULT bound and report it found. A CHECK under the reserved bound-proof
// prefix left on the partition, as a run under other partitions would name
// it, is dropped. The dry run's readings admit both statements the same way.
func TestCreatePartitionOnlineFindsTheDefaultPartitionBesideADetachPendingPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `DROP TABLE %[1]s.events_default`)
		_, err := f.createOnline(t, createEventsRestOnline)
		require.NoError(t, err)
		const leftover = "pgsprite_attach_bound_0123456789abcdef"
		f.exec(t, `
			ALTER TABLE %[1]s.events_rest ADD CONSTRAINT pgsprite_attach_bound_0123456789abcdef
				CHECK (day < '2026-01-01' OR day >= '2027-01-01') NOT VALID;
			UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
				WHERE inhrelid = '%[1]s.events_2026'::regclass`)

		create := fmt.Sprintf(createEventsRestOnline, f.schema)
		opensWindow, err := AdmitCreatePartitionParent(t.Context(), f.pool, create, false)
		require.NoError(t, err)
		assert.False(t, opensWindow)
		opensWindow, err = AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachEventsRestDefault, f.schema), false)
		require.NoError(t, err)
		assert.False(t, opensWindow)

		again, err := f.createOnline(t, createEventsRestOnline)
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Equal(t, "DEFAULT", again.Bound)
		assert.Equal(t, []AttachPartitionStep{
			{Kind: AttachPartitionStepTable, Name: "events_rest", Action: "found"},
			{Kind: AttachPartitionStepBoundProof, Name: leftover, Action: attachPartitionStepDropped},
		}, again.Steps)
		assert.Empty(t, f.proofConstraints(t, "events_rest"))

		attach, err := f.attachOnlineTo(t, "events", f.pool, attachEventsRestDefault, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, attach.Attached)
		assert.Equal(t, "DEFAULT", attach.Bound)
		assert.Empty(t, attach.Steps)
	})
}

// events_2026 is a partition of events under its 2026 range, and the parent
// has no DEFAULT partition. CREATE TABLE events_2026 PARTITION OF events
// DEFAULT names it with a DEFAULT bound: the plain statement fails on the
// name taken, and the online create must not report the bounded partition
// found as though it were the DEFAULT partition the statement asks for. It
// is refused as attached under another bound, and left as it is.
func TestCreatePartitionOnlineRefusesADefaultBoundOverAPartitionUnderARange(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `DROP TABLE %[1]s.events_default`)

		rep, err := f.createOnline(t, `CREATE TABLE %[1]s.events_2026
			PARTITION OF %[1]s.events
			DEFAULT`)
		require.ErrorIs(t, err, errAttachedUnderAnotherBound)
		assert.Equal(t, CodeAttachPartitionUnderAnotherBound, OutcomeCode(err))
		assert.False(t, rep.Attached)
		assert.Equal(t, []AttachPartitionStep{{Kind: AttachPartitionStepTable, Name: "events_2026", Action: "found"}}, rep.Steps)
		assert.Equal(t, "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')", f.partitionBound(t, "events_2026"))
	})
}

// leaveStoppedDefaultCreate leaves what the online create of events_rest as
// events' DEFAULT partition leaves when it stops after its proof step: the
// table, standalone and empty, created LIKE the parent as the create step
// creates it, carrying the validated proof the attach renders for a DEFAULT
// bound from the parent's partitions now, under the name the attach gives
// it. It returns that name.
func (f attachProofFixture) leaveStoppedDefaultCreate(t *testing.T) string {
	t.Helper()
	f.exec(t, `CREATE TABLE %[1]s.events_rest (LIKE %[1]s.events
		INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING STORAGE INCLUDING COMPRESSION INCLUDING CONSTRAINTS)`)
	check, _, err := f.derive(t, attachEventsRestDefault)
	require.NoError(t, err)
	proof := attachProof{kind: attachProofBound, expr: check}
	f.prove(t, "events_rest", proof.name(), check)
	return proof.name()
}

// A DEFAULT create of events_rest stopped after its proof step. The rerun
// of the same CREATE finds the table standalone and empty, finds the proof
// it renders already validated, and attaches the table as the DEFAULT
// partition; the ATTACH drops the proof in its own transaction.
func TestCreatePartitionOnlineResumesADefaultCreateThatStoppedAfterItsProof(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `DROP TABLE %[1]s.events_default`)
		proof := f.leaveStoppedDefaultCreate(t)

		rep, err := f.createOnline(t, createEventsRestOnline)
		require.NoError(t, err)
		require.NotEmpty(t, rep.Steps)
		assert.Equal(t, AttachPartitionStep{Kind: AttachPartitionStepTable, Name: "events_rest", Action: "found"}, rep.Steps[0])
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepBoundProof, Name: proof, Action: string(attachProofFound)})
		assert.True(t, rep.Attached)
		assert.Equal(t, "DEFAULT", f.partitionBound(t, "events_rest"))
		assert.Empty(t, f.proofConstraints(t, "events_rest"))
	})
}

// A DEFAULT create of events_rest stopped after its proof step, and the
// operator then creates events_rest under a range instead. The run resumes
// the table the stopped run left and drops the DEFAULT proof before it
// proves the range: rendered from the partitions that stood then, it would
// stay on the partition and refuse rows of a range attached here later.
func TestCreatePartitionOnlineDropsAStoppedDefaultCreatesProofWhenItCreatesUnderARange(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `DROP TABLE %[1]s.events_default`)
		proof := f.leaveStoppedDefaultCreate(t)

		rep, err := f.createOnline(t, `CREATE TABLE %[1]s.events_rest
			PARTITION OF %[1]s.events
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepBoundProof, Name: proof, Action: attachPartitionStepDropped})
		assert.Equal(t, events2027Bound, f.partitionBound(t, "events_rest"))
		assert.Empty(t, f.proofConstraints(t, "events_rest"))
	})
}

// events' DEFAULT partition is partitioned, with a foreign table below it,
// whose rows no CHECK proves. A second DEFAULT partition is refused because
// a partitioned table has at most one, whatever the existing one holds: the
// create, its dry run, and the ATTACH of a standalone table as DEFAULT all
// give that reason rather than the unprovable DEFAULT partition, which a
// DEFAULT bound never needs to prove. The control: a range bound under the
// same parent needs the existing DEFAULT partition proven, and is refused
// for its foreign table.
func TestCreatePartitionOnlineRefusesASecondDefaultPartitionBesideAnUnprovableOne(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
		t.Cleanup(func() {
			_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP FOREIGN DATA WRAPPER IF EXISTS fdw_%s CASCADE`, f.schema))
			assert.NoError(t, err)
		})
		f.exec(t, `
			CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s;
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events
				DEFAULT
				PARTITION BY RANGE (day);
			CREATE FOREIGN TABLE %[1]s.events_remote PARTITION OF %[1]s.events_default
				FOR VALUES FROM ('2020-01-01') TO ('2021-01-01')
				SERVER srv_%[1]s;
			CREATE TABLE %[1]s.events_standalone (
				id bigint NOT NULL,
				day date NOT NULL
			)`)

		_, err := f.createOnline(t, createEventsRestOnline)
		require.ErrorIs(t, err, errSecondDefaultPartition)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.False(t, f.tableExists(t, "events_rest"))
		_, err = AdmitCreatePartitionParent(t.Context(), f.pool, fmt.Sprintf(createEventsRestOnline, f.schema), true)
		require.ErrorIs(t, err, errSecondDefaultPartition)
		_, err = f.attachOnlineTo(t, "events", f.pool, `ALTER TABLE %[1]s.events
			ATTACH PARTITION %[1]s.events_standalone
			DEFAULT`, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errSecondDefaultPartition)
		assert.Empty(t, f.partitionBound(t, "events_standalone"))

		_, err = f.createOnline(t, createEvents2027Online)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.NotErrorIs(t, err, errSecondDefaultPartition)
		assert.False(t, f.tableExists(t, "events_2027"))
	})
}

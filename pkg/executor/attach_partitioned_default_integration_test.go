package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online attach under a parent whose DEFAULT partition
// is itself partitioned: the exclusion proof goes on the DEFAULT partition
// and reaches every partition below it, the ATTACH scans none of them, and
// a DEFAULT partition with a foreign table below it is refused, at the
// resolve and again under the ATTACH's lock.

// eventsAttachSubDefault is eventsAttachParent with a DEFAULT partition
// split by id two levels deep: events_default_low is a plain table, and
// events_default_high is hash-partitioned. Ids from 1000 up have no
// partition below the DEFAULT partition. Its rows are all outside the 2027
// bound.
const eventsAttachSubDefault = `
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		day date NOT NULL
	) PARTITION BY RANGE (day);
	CREATE INDEX events_id_idx ON %[1]s.events (id);
	CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
		FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
	CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT
		PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.events_default_low PARTITION OF %[1]s.events_default
		FOR VALUES FROM (0) TO (100);
	CREATE TABLE %[1]s.events_default_high PARTITION OF %[1]s.events_default
		FOR VALUES FROM (100) TO (1000)
		PARTITION BY HASH (id);
	CREATE TABLE %[1]s.events_default_high_0 PARTITION OF %[1]s.events_default_high
		FOR VALUES WITH (MODULUS 2, REMAINDER 0);
	CREATE TABLE %[1]s.events_default_high_1 PARTITION OF %[1]s.events_default_high
		FOR VALUES WITH (MODULUS 2, REMAINDER 1);
	INSERT INTO %[1]s.events VALUES (1, '2030-06-01'), (150, '2031-01-01'), (151, '2031-02-01');
	CREATE TABLE %[1]s.events_2027 (
		id bigint NOT NULL,
		day date NOT NULL
	);
	CREATE INDEX events_2027_id_idx ON %[1]s.events_2027 (id);
	INSERT INTO %[1]s.events_2027 VALUES (2, '2027-03-01'), (3, '2027-09-01')`

// eventsDefaultTree is the DEFAULT partition and every partition below it.
var eventsDefaultTree = []string{
	"events_default", "events_default_low", "events_default_high", "events_default_high_0", "events_default_high_1",
}

// withForeignDefaultPartition adds a foreign table below the DEFAULT
// partition, for ids from 1000 up.
func (f attachProofFixture) withForeignDefaultPartition(t *testing.T) {
	t.Helper()
	wrapper := "fdw_" + f.schema
	f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP FOREIGN DATA WRAPPER IF EXISTS %s CASCADE`, wrapper))
		assert.NoError(t, err)
	})
	f.exec(t, `CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s`)
	f.exec(t, `CREATE FOREIGN TABLE %[1]s.events_default_fx PARTITION OF %[1]s.events_default
		FOR VALUES FROM (1000) TO (2000) SERVER srv_%[1]s`)
}

// The run proves the DEFAULT partition's exclusion on it, which reaches
// every partition below it, validated, and attaches the table. The ATTACH
// scans neither the table nor any partition below the DEFAULT partition,
// and the proofs go off every table of the DEFAULT partition's tree with
// it. A rerun finds the partition and gives it nothing.
func TestAttachPartitionOnlineUnderASubPartitionedDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		pool, notices := f.debugPool(t)

		rep, err := f.attachOnlineTo(t, "events", pool, attachEvents2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		require.True(t, rep.Attached)
		last := rep.Steps[len(rep.Steps)-1]
		assert.Equal(t, AttachPartitionStepDefaultProof, last.Kind)
		assert.Equal(t, "added", last.Action)
		got := notices()
		validated := lastIndex(got, `verifying table "events_default_high_1"`)
		require.GreaterOrEqual(t, validated, 0, "the DEFAULT partition's proof validated its leaves: %q", got)
		assert.Equal(t, []string{
			`partition constraint for table "events_2027" is implied by existing constraints`,
			`updated partition constraint for default partition "events_default" is implied by existing constraints`,
		}, got[validated+1:], "the ATTACH scanned nothing")
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", f.partitionBound(t, "events_2027"))
		assert.Empty(t, f.proofConstraints(t, "events_2027"))
		for _, table := range eventsDefaultTree {
			assert.Empty(t, f.proofConstraints(t, table), table)
		}

		again, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Empty(t, again.Steps)
	})
}

// A foreign table below the DEFAULT partition holds rows the server does
// not read when it validates a CHECK, so the exclusion proof cannot prove
// them. The run and its dry-run admission refuse the attach before anything
// is added.
func TestAttachPartitionOnlineRefusesAForeignTableBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		f.withForeignDefaultPartition(t)

		rep, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		assert.Empty(t, f.partitionBound(t, "events_2027"))
		assert.Empty(t, f.proofConstraints(t, "events_2027"))
		assert.Empty(t, f.proofConstraints(t, "events_default"))

		_, err = AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachEvents2027Online, f.schema), true)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
	})
}

// A foreign table created below the DEFAULT partition after its proof was
// validated is not covered by it. The attach step reads the DEFAULT
// partition's tree again under the ATTACH's ACCESS EXCLUSIVE, refuses it,
// and attaches nothing.
func TestAttachPartitionOnlineRefusesAForeignTableCreatedBelowTheDefaultPartitionAfterItsProof(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		target := f.attachTarget(t)
		f.withForeignDefaultPartition(t)

		_, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, nil)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Empty(t, f.partitionBound(t, "events_2027"), "nothing was attached")
	})
}

// A writer holds a leaf two levels below the DEFAULT partition. The proof's
// drop in the ATTACH's transaction locks that leaf too, so the step waits
// outside the lock queue for the writer, reported on the DEFAULT partition
// whose tree it waits on, then attaches once it ends.
func TestAttachPartitionOnlineWaitsOutAWriterOfALeafBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		f.attachWaitsOutAWriterOn(t, f.attachTarget(t), "events_default_high_1", "events_default")
	})
}

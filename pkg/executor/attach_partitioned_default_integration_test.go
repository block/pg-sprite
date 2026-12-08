package executor

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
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
	f.withForeignServer(t)
	f.exec(t, `CREATE FOREIGN TABLE %[1]s.events_default_fx PARTITION OF %[1]s.events_default
		FOR VALUES FROM (1000) TO (2000) SERVER srv_%[1]s`)
}

// withEventsDefaultMid adds events_default_mid below the DEFAULT partition,
// for ids 2000 to 3000, itself partitioned by id and empty.
func (f attachProofFixture) withEventsDefaultMid(t *testing.T) {
	t.Helper()
	f.exec(t, `CREATE TABLE %[1]s.events_default_mid PARTITION OF %[1]s.events_default
		FOR VALUES FROM (2000) TO (3000)
		PARTITION BY RANGE (id)`)
}

// withNestedForeignDefaultPartition adds a foreign table two levels below
// the DEFAULT partition, under events_default_mid, for ids 2000 to 2500.
func (f attachProofFixture) withNestedForeignDefaultPartition(t *testing.T) {
	t.Helper()
	f.withForeignServer(t)
	f.exec(t, `CREATE FOREIGN TABLE %[1]s.events_default_mid_fx PARTITION OF %[1]s.events_default_mid
		FOR VALUES FROM (2000) TO (2500) SERVER srv_%[1]s`)
}

// withForeignServer creates a foreign data wrapper and a server for the
// fixture's schema, dropped with everything on them when the test ends.
func (f attachProofFixture) withForeignServer(t *testing.T) {
	t.Helper()
	wrapper := "fdw_" + f.schema
	f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP FOREIGN DATA WRAPPER IF EXISTS %s CASCADE`, wrapper))
		assert.NoError(t, err)
	})
	f.exec(t, `CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s`)
}

// insertEvent inserts one row through the parent, which routes it.
func (f attachProofFixture) insertEvent(t *testing.T, id int, day string) error {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{f.schema, "events"}.Sanitize()+" VALUES ($1, $2::date)", id, day)
	return err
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

		opensWindow, err := AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachEvents2027Online, f.schema), true)
		require.NoError(t, err, "the dry run admits a two-level DEFAULT partition of plain tables")
		assert.True(t, opensWindow, "the DEFAULT partition's proof opens the write window")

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
		f.attachWaitsOutAHolderOn(t, f.attachTarget(t), "events_default_high_1", "ROW EXCLUSIVE", "events_default")
	})
}

// A row dated May 2027 with id 152 is inside the new bound, and the parent
// routes it two levels below the DEFAULT partition, into a hash partition
// of events_default_high. The DEFAULT partition's proof reaches that leaf
// only through inheritance, so its VALIDATE fails there: the run stops with
// a data fault naming the DEFAULT partition's CHECK, attaches nothing, and
// the CHECK is gone from every table of the DEFAULT partition's tree.
func TestAttachPartitionOnlineStopsOnARowInsideTheBoundBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		require.NoError(t, f.insertEvent(t, 152, "2027-05-01"))
		var inLeaf int
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{f.schema, "events_default_high"}.Sanitize()+" WHERE id = 152").Scan(&inLeaf))
		require.Equal(t, 1, inLeaf, "the row sits in a leaf below events_default_high")
		_, exclusion, err := f.derive(t, attachEvents2027Online)
		require.NoError(t, err)
		wantName := f.proofOn(t, attachProofDefault, "events_default", exclusion).name()

		_, err = f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "want an *AttachProofViolationError, got %v", err)
		assert.Equal(t, "events_default", violation.Table)
		assert.Equal(t, wantName, violation.Constraint)
		assert.Equal(t, AttachProofViolationDefault, violation.Kind)
		assert.NoError(t, violation.DropErr, "the DEFAULT partition's proof was dropped")
		assert.Equal(t, CodeDataFault, OutcomeCode(err))
		assert.Empty(t, f.partitionBound(t, "events_2027"), "nothing was attached")
		for _, table := range eventsDefaultTree {
			assert.Empty(t, f.proofConstraints(t, table), table)
		}
	})
}

// While the DEFAULT partition's proof stands, a write the parent routes
// into its tree inside the new bound is refused in a leaf two levels down,
// which carries the CHECK only by inheritance, and a write outside the
// bound goes on. That is the window --accept-default-write-window names. A
// host that will not rerun the attach lists the proof as a leftover and
// drops it, after which no table of the tree carries it and the write the
// window refused succeeds.
func TestAttachPartitionOnlineDefaultProofWindowAndLeftoversBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		_, exclusion, err := f.derive(t, attachEvents2027Online)
		require.NoError(t, err)
		deflt := f.proofOn(t, attachProofDefault, "events_default", exclusion)
		_, err = ensureAttachProof(t.Context(), f.pool, deflt, attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)

		err = f.insertEvent(t, 152, "2027-05-01")
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "want a server error, got %v", err)
		assert.Equal(t, sqlstateCheckConstraintViolation, pgErr.Code)
		assert.Equal(t, deflt.name(), pgErr.ConstraintName)
		require.NoError(t, f.insertEvent(t, 153, "2031-03-01"), "a write outside the bound goes on")

		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
		require.NoError(t, err)
		attachSQL := fmt.Sprintf(attachEvents2027Online, f.schema)
		left, err := AttachLeftovers(t.Context(), f.pool, pt, attachSQL)
		require.NoError(t, err)
		want := []AttachLeftover{{Kind: AttachLeftoverDefaultProof, Schema: f.schema, Table: "events_default", Constraint: deflt.name(), Validated: true}}
		assert.Equal(t, want, left)

		dropped, err := DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, attachSQL, left, attachFlowOptions.HolderWait)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		for _, table := range eventsDefaultTree {
			assert.Empty(t, f.proofConstraints(t, table), table)
		}
		left, err = AttachLeftovers(t.Context(), f.pool, pt, attachSQL)
		require.NoError(t, err)
		assert.Empty(t, left)
		require.NoError(t, f.insertEvent(t, 152, "2027-05-01"), "with the proof gone the write is taken")
	})
}

// A session holds ACCESS EXCLUSIVE on a leaf two levels below the DEFAULT
// partition. The dry run reads the DEFAULT partition's tree from the
// catalog without locking its partitions, so it answers at once rather
// than queueing behind that session.
func TestAdmitAttachPartitionDoesNotWaitOnALeafBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachSubDefault)
		f.holdLock(t, "events_default_high_1", "ACCESS EXCLUSIVE")

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		opensWindow, err := AdmitAttachPartition(ctx, f.pool, fmt.Sprintf(attachEvents2027Online, f.schema), true)
		require.NoError(t, err, "the dry run must not wait on the leaf's lock")
		assert.True(t, opensWindow)
	})
}

// A foreign table two levels below the DEFAULT partition, under a
// partitioned events_default_mid, is refused like one directly below it:
// the tree check walks every level. The run and the dry run refuse it
// before anything is added, and the attach step refuses one created there
// after the run resolved its tables.
func TestAttachPartitionOnlineRefusesAForeignTableTwoLevelsBelowTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("present when the run starts", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsAttachSubDefault)
			f.withEventsDefaultMid(t)
			f.withNestedForeignDefaultPartition(t)

			rep, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, attachFlowOptions, RunStep{})
			require.ErrorIs(t, err, ErrAttachPartitionTable)
			assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
			assert.Empty(t, rep.Steps)
			assert.Empty(t, f.proofConstraints(t, "events_default"))

			_, err = AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachEvents2027Online, f.schema), true)
			require.ErrorIs(t, err, ErrAttachPartitionTable)
		})

		t.Run("created after the run resolved its tables", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsAttachSubDefault)
			f.withEventsDefaultMid(t)
			target := f.attachTarget(t)
			f.withNestedForeignDefaultPartition(t)

			_, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, nil)
			require.ErrorIs(t, err, ErrAttachPartitionTable)
			assert.Empty(t, f.partitionBound(t, "events_2027"), "nothing was attached")
		})
	})
}

package executor

import (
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

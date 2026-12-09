package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests attach a partitioned table under a parent whose unique key
// does not contain the partition key of that table, or of a partition below
// it. PostgreSQL requires a unique index on a partitioned table to contain
// its partition key, so the table could never get the parent's key, and the
// ATTACH could never adopt it. The online attach reads that from the catalog
// and refuses it before it gives the table anything, and so does its dry
// run.

// eventsByRegion is partitioned by region and has a DEFAULT partition with
// a row in it. Its unique key is added by each test, so the test shows the
// key it refuses on.
const eventsByRegion = `
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		region text NOT NULL,
		day date NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.events_us PARTITION OF %[1]s.events
		FOR VALUES IN ('us');
	CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
	INSERT INTO %[1]s.events VALUES
		(1, 'us', '2027-01-02'),
		(2, 'apac', '2027-01-03')`

// eventsEuByDay is a table to attach to events for 'eu', itself partitioned
// by day, which a unique key on (id, region) does not contain. Its columns
// allow NULL, so a run that went ahead would set them NOT NULL first.
const eventsEuByDay = `
	CREATE TABLE %[1]s.events_eu (
		id bigint,
		region text,
		day date
	) PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.events_eu_2027 PARTITION OF %[1]s.events_eu
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
	CREATE TABLE %[1]s.events_eu_2028 PARTITION OF %[1]s.events_eu
		FOR VALUES FROM ('2028-01-01') TO ('2029-01-01');
	INSERT INTO %[1]s.events_eu VALUES
		(3, 'eu', '2027-03-01'),
		(4, 'eu', '2028-04-01')`

// eventsEuByRegionThenDay is a table to attach to events for 'eu',
// partitioned by region, which a unique key on (id, region) contains, with
// its one partition sub-partitioned by day, which the key does not contain.
const eventsEuByRegionThenDay = `
	CREATE TABLE %[1]s.events_eu (
		id bigint,
		region text,
		day date
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.events_eu_all PARTITION OF %[1]s.events_eu
		FOR VALUES IN ('eu')
		PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.events_eu_all_2027 PARTITION OF %[1]s.events_eu_all
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
	INSERT INTO %[1]s.events_eu VALUES
		(3, 'eu', '2027-03-01')`

const attachEventsEuOnline = `ALTER TABLE %[1]s.events
	ATTACH PARTITION events_eu
	FOR VALUES IN ('eu')`

// catalogOf snapshots each table as the catalog holds it.
func (f attachProofFixture) catalogOf(t *testing.T, tables []string) map[string][]string {
	t.Helper()
	got := make(map[string][]string, len(tables))
	for _, table := range tables {
		got[table] = f.partitionCatalog(t, table)
	}
	return got
}

// requireUncoveredKeyRefused asserts that both the run and the dry run's
// admission refuse the attach with the key step's own error, naming the
// derived index the table would have been given for the parent's key and
// the table whose partition key that index lacks, and that the run left
// every table of tree, and the DEFAULT partition, as it found them.
func (f attachProofFixture) requireUncoveredKeyRefused(t *testing.T, parentKey string, tree []string, want MissingPartitionKey) {
	t.Helper()
	wantErr := &UniqueIndexPartitionKeyError{
		Schema:  f.schema,
		Index:   derivedPartitionIndexName(parentKey, f.tableOID(t, "events_eu")),
		Missing: []MissingPartitionKey{want},
	}
	watched := append([]string{"events_default"}, tree...)
	before := f.catalogOf(t, watched)

	rep, err := f.attachOnlineTo(t, "events", f.pool, attachEventsEuOnline, attachFlowOptions, RunStep{})
	require.ErrorIs(t, err, ErrUniqueIndexPartitionKey)
	assert.Equal(t, CodeUniqueIndexPartitionKey, OutcomeCode(err))
	var runErr *UniqueIndexPartitionKeyError
	require.ErrorAs(t, err, &runErr)
	assert.Equal(t, wantErr, runErr)
	assert.Empty(t, rep.Steps, "nothing was added")
	assert.False(t, rep.Attached)
	assert.Empty(t, f.partitionBound(t, "events_eu"), "not attached")
	// No bound or DEFAULT proof, NOT NULL, CHECK, key, or index reached
	// the table, a partition below it, or the DEFAULT partition.
	assert.Equal(t, before, f.catalogOf(t, watched))

	_, err = AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachEventsEuOnline, f.schema), true)
	require.ErrorIs(t, err, ErrUniqueIndexPartitionKey)
	var admitErr *UniqueIndexPartitionKeyError
	require.ErrorAs(t, err, &admitErr)
	assert.Equal(t, wantErr, admitErr)
}

// A parent PRIMARY KEY, UNIQUE constraint, or unique index on (id, region)
// does not contain day, the partition key of events_eu, so the table could
// never be given it. The run refuses before it proves the bound or sets a
// NOT NULL on the table, and the dry run refuses it too.
func TestAttachPartitionOnlineRefusesAPartitionedTableAParentKeyCannotCover(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		tree := []string{"events_eu", "events_eu_2027", "events_eu_2028"}
		missing := func(f attachProofFixture) MissingPartitionKey {
			return MissingPartitionKey{Schema: f.schema, Table: "events_eu", Columns: []string{"day"}}
		}

		t.Run("a UNIQUE constraint", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsByRegion)
			f.exec(t, `ALTER TABLE %[1]s.events
				ADD CONSTRAINT events_id_region_key UNIQUE (id, region)`)
			f.exec(t, eventsEuByDay)
			f.requireUncoveredKeyRefused(t, "events_id_region_key", tree, missing(f))
		})

		t.Run("a PRIMARY KEY", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsByRegion)
			f.exec(t, `ALTER TABLE %[1]s.events
				ADD CONSTRAINT events_pkey PRIMARY KEY (id, region)`)
			f.exec(t, eventsEuByDay)
			f.requireUncoveredKeyRefused(t, "events_pkey", tree, missing(f))
		})

		t.Run("a unique index that backs no constraint", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsByRegion)
			f.exec(t, `CREATE UNIQUE INDEX events_id_region_idx
				ON %[1]s.events (id, region)`)
			f.exec(t, eventsEuByDay)
			f.requireUncoveredKeyRefused(t, "events_id_region_idx", tree, missing(f))
		})
	})
}

// The key on (id, region) contains region, the partition key of events_eu
// itself, but not day, the partition key of events_eu_all below it, and a
// unique index must contain the partition key of every partitioned table
// it is built on. The run refuses before it adds anything, naming the
// sub-partitioned partition, and the dry run refuses it too.
func TestAttachPartitionOnlineRefusesASubPartitionAParentKeyCannotCover(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsByRegion)
		f.exec(t, `ALTER TABLE %[1]s.events
			ADD CONSTRAINT events_id_region_key UNIQUE (id, region)`)
		f.exec(t, eventsEuByRegionThenDay)

		f.requireUncoveredKeyRefused(t, "events_id_region_key",
			[]string{"events_eu", "events_eu_all", "events_eu_all_2027"},
			MissingPartitionKey{Schema: f.schema, Table: "events_eu_all", Columns: []string{"day"}})
	})
}

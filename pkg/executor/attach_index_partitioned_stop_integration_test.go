package executor

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// requireAttachCancel asserts out is the attach's error after a stop of the
// index step's partitioned build, coded code, and returns its typed form.
func requireAttachCancel(t *testing.T, out attachOutcome, code Code) *PartitionedIndexCancelError {
	t.Helper()
	cancelled, ok := errors.AsType[*PartitionedIndexCancelError](out.err)
	require.True(t, ok, "the stopped attach reports what its cleanup removed and left: %v", out.err)
	assert.Equal(t, code, OutcomeCode(out.err))
	return cancelled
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

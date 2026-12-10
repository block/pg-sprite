package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

// pt150 creates a table partitioned by region with three partitions, eu
// first, and fills each with rows whose b is given by bExpr over g, the row
// number from 1 to 10.
func (f partitionedFixture) pt150(t *testing.T, bExpr string) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %s.pt150 (
		    id     bigint NOT NULL,
		    b      int NOT NULL,
		    region text NOT NULL
		) PARTITION BY LIST (region)`, f.schema)
	for _, region := range []string{"eu", "us", "ap"} {
		f.exec(t, `CREATE TABLE %[1]s.pt150_%[2]s PARTITION OF %[1]s.pt150 FOR VALUES IN ('%[2]s')`, f.schema, region)
		f.exec(t, `INSERT INTO %[1]s.pt150 (id, b, region) SELECT g, %[2]s, '%[3]s' FROM generate_series(1, 10) g`, f.schema, bExpr, region)
	}
}

// insertTwice writes the same (b, region) twice to the table and returns the
// error of the second write.
func (f partitionedFixture) insertTwice(t *testing.T, region string) error {
	t.Helper()
	f.exec(t, `INSERT INTO %s.pt150 (id, b, region) VALUES (1, 7, '%s')`, f.schema, region)
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.pt150 (id, b, region) VALUES (2, 7, '%s')`, f.schema, region))
	return err
}

// requireDataFault asserts err is the partitioned build's data fault on
// partition, with the server's duplicate-key error in its chain.
func requireDataFault(t *testing.T, err error, partition string) *executor.PartitionedIndexDataFaultError {
	t.Helper()
	fault, ok := errors.AsType[*executor.PartitionedIndexDataFaultError](err)
	require.True(t, ok, "a partition's duplicate rows stop the build with its data fault: %v", err)
	assert.Equal(t, partition, fault.Table)
	assert.Equal(t, executor.CodeDataFault, executor.OutcomeCode(err))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, sqlstateUniqueViolation, pgErr.Code)
	return fault
}

func droppedNames(fault *executor.PartitionedIndexDataFaultError) []string {
	var names []string
	for _, d := range fault.Dropped {
		names = append(names, d.Index)
	}
	return names
}

// The rows of every pt150 partition repeat b, so CREATE UNIQUE INDEX
// pt150_b_region_uq ON pt150 (b, region) stops at the first partition, eu.
// The build had created the parent's ON ONLY index, invalid but ready and
// unique, and the eu partition's index, which the failed build left
// invalid. A rerun meets the same rows, so the build drops both, and no
// partition index was attached to the parent's, so dropping it touches only
// the catalog. Left in place, the parent's index would be cloned, valid and
// unique, onto every partition created afterwards; with it gone, a partition
// created afterwards takes the same key twice.
func TestBuildPartitionedIndexDropsWhatAUniqueDataFaultCreated(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t, "g % 3")
		stmt := fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_region_uq ON %s.pt150 (b, region)`, f.schema)

		_, err := f.buildErr(t, "pt150", stmt)

		fault := requireDataFault(t, err, "pt150_eu")
		assert.Equal(t, []string{f.derived(t, "pt150_b_region_uq", "pt150_eu"), "pt150_b_region_uq"}, droppedNames(fault),
			"the failed partition index first, then the parent's")
		assert.Empty(t, fault.Left)
		f.requireNothingBuilt(t, "pt150", "pt150_eu", "pt150_us", "pt150_ap")

		f.exec(t, `CREATE TABLE %[1]s.pt150_sa PARTITION OF %[1]s.pt150 FOR VALUES IN ('sa')`, f.schema)
		assert.Zero(t, f.indexCount(t, "pt150_sa"), "the new partition inherits no index")
		assert.NoError(t, f.insertTwice(t, "sa"), "the new partition takes a key twice, as the declared schema allows")
	})
}

// The control for the test above: with b unique within each partition the
// build finishes and the parent's index is valid, and a partition created
// afterwards gets a valid unique index cloned from it, which refuses the same
// key twice. The duplicate write above succeeding is therefore the absence
// of that index, not a write the index would let through.
func TestBuildPartitionedIndexLeavesAValidUniqueParentWhenTheRowsAreUnique(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t, "g")
		stmt := fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_region_uq ON %s.pt150 (b, region)`, f.schema)

		rep := f.build(t, "pt150", stmt)

		assert.True(t, rep.ParentCreated)
		f.requireCovered(t, "pt150", "pt150_b_region_uq", "pt150_eu", "pt150_us", "pt150_ap")
		f.exec(t, `CREATE TABLE %[1]s.pt150_sa PARTITION OF %[1]s.pt150 FOR VALUES IN ('sa')`, f.schema)
		assert.Equal(t, []string{"pt150_sa_b_region_idx"}, f.attachedTo(t, "pt150_sa", "pt150_b_region_uq"))
		var pgErr *pgconn.PgError
		require.ErrorAs(t, f.insertTwice(t, "sa"), &pgErr)
		assert.Equal(t, sqlstateUniqueViolation, pgErr.Code)
	})
}

// Only the us partition repeats b, so eu's index is built and attached to
// the parent's before the build stops at us. The build drops us's failed
// index, but dropping the parent's would also drop eu's, so it leaves the
// parent's index and names it with the DROP INDEX that removes it.
func TestBuildPartitionedIndexLeavesAParentAPartitionIndexIsAttachedTo(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t, "g")
		f.exec(t, `UPDATE %s.pt150_us SET b = 1`, f.schema)
		stmt := fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_region_uq ON %s.pt150 (b, region)`, f.schema)

		_, err := f.buildErr(t, "pt150", stmt)

		fault := requireDataFault(t, err, "pt150_us")
		assert.Equal(t, []string{f.derived(t, "pt150_b_region_uq", "pt150_us")}, droppedNames(fault))
		require.Len(t, fault.Left, 1)
		left := fault.Left[0]
		assert.Equal(t, "pt150_b_region_uq", left.Index)
		assert.Equal(t, "pt150", left.Table)
		assert.True(t, left.Partitioned)
		assert.Equal(t, "DROP INDEX "+pgx.Identifier{f.schema, "pt150_b_region_uq"}.Sanitize(), left.Drop)
		require.Error(t, left.Cause)
		parent, ok := f.indexesOn(t, "pt150")["pt150_b_region_uq"]
		require.True(t, ok)
		assert.False(t, parent.valid)
		assert.Equal(t, []string{f.derived(t, "pt150_b_region_uq", "pt150_eu")}, f.attachedTo(t, "pt150_eu", "pt150_b_region_uq"))
		assert.Zero(t, f.indexCount(t, "pt150_us"), "the failed index on us is dropped")
	})
}

// A session holds a lock on pt150 that the parent index's drop waits for,
// so the drop runs out of its lock_timeout. The build does not wait longer
// or leave the index silently: it names the parent's index, the lock wait
// that kept it, and the DROP INDEX that removes it, which an operator runs
// once the holder is gone.
func TestBuildPartitionedIndexNamesAParentItCouldNotLockAfterADataFault(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.pt150(t, "g % 3")
		holder, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() {
			// Redundant safety closer: the test rolls the holder back itself,
			// and a second rollback returns the closed transaction's error.
			_ = holder.Rollback(context.WithoutCancel(t.Context()))
		})
		_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE ONLY %s.pt150 IN ACCESS SHARE MODE`, f.schema))
		require.NoError(t, err)
		stmt := fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_region_uq ON %s.pt150 (b, region)`, f.schema)

		_, err = f.buildErr(t, "pt150", stmt)

		fault := requireDataFault(t, err, "pt150_eu")
		assert.Equal(t, []string{f.derived(t, "pt150_b_region_uq", "pt150_eu")}, droppedNames(fault))
		require.Len(t, fault.Left, 1)
		left := fault.Left[0]
		assert.Equal(t, "pt150_b_region_uq", left.Index)
		budget, ok := errors.AsType[*executor.BudgetError](left.Cause)
		require.True(t, ok, "the parent's index was left because its drop ran out of the lock budget: %v", left.Cause)
		assert.Equal(t, executor.CauseLock, budget.Cause)
		assert.Contains(t, err.Error(), left.Drop, "the error names the statement that removes the index")

		require.NoError(t, holder.Rollback(t.Context()))
		f.exec(t, "%s", left.Drop)
		f.requireNothingBuilt(t, "pt150", "pt150_eu", "pt150_us", "pt150_ap")
	})
}

// The eu partition of pt150 is partitioned again, by kind, and its leaf
// eu_a repeats the key. The build had created the parent's index and eu's
// own ON ONLY index, which is attached to the parent's only once all of
// eu's partitions have theirs, so neither has a partition index attached:
// the build drops eu_a's failed index, then eu's, then the parent's.
func TestBuildPartitionedIndexDropsASubPartitionIndexAfterADataFault(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %s.pt150 (
			    id     bigint NOT NULL,
			    b      int NOT NULL,
			    region text NOT NULL,
			    kind   text NOT NULL
			) PARTITION BY LIST (region)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.pt150_eu PARTITION OF %[1]s.pt150 FOR VALUES IN ('eu') PARTITION BY LIST (kind)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.pt150_eu_a PARTITION OF %[1]s.pt150_eu FOR VALUES IN ('a')`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.pt150_us PARTITION OF %[1]s.pt150 FOR VALUES IN ('us')`, f.schema)
		f.exec(t, `INSERT INTO %s.pt150 (id, b, region, kind) SELECT g, 1, 'eu', 'a' FROM generate_series(1, 3) g`, f.schema)
		stmt := fmt.Sprintf(`CREATE UNIQUE INDEX pt150_b_uq ON %s.pt150 (b, region, kind)`, f.schema)

		_, err := f.buildErr(t, "pt150", stmt)

		fault := requireDataFault(t, err, "pt150_eu_a")
		assert.Equal(t, []string{
			f.derived(t, "pt150_b_uq", "pt150_eu_a"),
			f.derived(t, "pt150_b_uq", "pt150_eu"),
			"pt150_b_uq",
		}, droppedNames(fault))
		assert.Empty(t, fault.Left)
		f.requireNothingBuilt(t, "pt150", "pt150_eu", "pt150_eu_a", "pt150_us")
	})
}

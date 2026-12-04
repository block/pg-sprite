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

// regionsWithDuplicateUS creates orders, partitioned by region, with three
// leaf partitions built in the order eu, us, ap: eu and ap hold distinct
// totals, and us holds the total 7 twice, so a unique index on (region,
// total) builds on eu and then fails on us before it reaches ap.
func (f partitionedFixture) regionsWithDuplicateUS(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %s.orders (
		    id     bigint NOT NULL,
		    region text NOT NULL,
		    total  int
		) PARTITION BY LIST (region)`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders FOR VALUES IN ('eu')`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.orders_us PARTITION OF %[1]s.orders FOR VALUES IN ('us')`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.orders_ap PARTITION OF %[1]s.orders FOR VALUES IN ('ap')`, f.schema)
	f.exec(t, `
		INSERT INTO %s.orders (id, region, total) VALUES
		    (1, 'eu', 1),
		    (2, 'eu', 2),
		    (3, 'us', 7),
		    (4, 'us', 7),
		    (5, 'ap', 3)`, f.schema)
}

// A unique build stopped by one partition's duplicate rows removes what it
// made: the parent's index, eu's index attached to it, and the invalid index
// the failed build left on us. Kept, the parent's invalid unique index would
// be copied by PostgreSQL onto every partition created later as a valid
// unique index, refusing writes the schema allows. So a partition created
// afterwards takes two rows with the same key, and once the duplicates are
// deleted the same statement runs from the beginning and covers every
// partition.
func TestBuildPartitionedIndexRemovesAUniqueBuildStoppedByDuplicateRows(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.regionsWithDuplicateUS(t)
		stmt := fmt.Sprintf("CREATE UNIQUE INDEX orders_total_uq ON %s.orders (region, total)", f.schema)
		leftover := f.derived(t, "orders_total_uq", "orders_us")

		_, err := f.buildErr(t, "orders", stmt)

		require.Error(t, err)
		assert.Equal(t, executor.CodeDataFault, executor.OutcomeCode(err), "the rows are what the operator corrects")
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok)
		assert.Equal(t, sqlstateUniqueViolation, pgErr.Code)
		unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		assert.Equal(t, []string{
			pgx.Identifier{f.schema, "orders_total_uq"}.Sanitize(),
			pgx.Identifier{f.schema, leftover}.Sanitize(),
		}, unwound.Removed)
		assert.Empty(t, unwound.Remaining)
		assert.NoError(t, unwound.Unwind)
		for _, table := range []string{"orders", "orders_eu", "orders_us", "orders_ap"} {
			assert.Empty(t, f.indexesOn(t, table), "%s keeps no index of the stopped build", table)
		}

		// The symptom the unwind removes: a partition created now inherits
		// no unique index, so it takes the same key twice.
		f.exec(t, `CREATE TABLE %[1]s.orders_au PARTITION OF %[1]s.orders FOR VALUES IN ('au')`, f.schema)
		assert.Empty(t, f.indexesOn(t, "orders_au"))
		f.exec(t, `INSERT INTO %s.orders (id, region, total) VALUES (6, 'au', 9)`, f.schema)
		f.exec(t, `INSERT INTO %s.orders (id, region, total) VALUES (7, 'au', 9)`, f.schema)

		f.exec(t, `DELETE FROM %s.orders WHERE id IN (4, 7)`, f.schema)

		rep := f.build(t, "orders", stmt)

		assert.True(t, rep.ParentCreated, "the rerun starts from the beginning")
		for _, w := range rep.Worked {
			assert.Equal(t, executor.PartitionIndexBuilt, w.Action, "partition %s", w.Table)
			assert.False(t, w.RecoveredDebris, "partition %s has no debris to recover", w.Table)
		}
		f.requireCovered(t, "orders", "orders_total_uq", "orders_eu", "orders_us", "orders_ap", "orders_au")
	})
}

// A sub-partitioned partition gets its own index before its partitions do,
// and is attached only once they all have theirs. When one of them fails on
// its rows, that index is attached to nothing, so dropping the parent's index
// would leave it behind, and the sub-partitioned table would copy it onto
// every partition created under it later. The unwind removes it too.
func TestBuildPartitionedIndexRemovesTheUnattachedIndexOfASubPartitionedPartition(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %s.orders (
			    id     bigint NOT NULL,
			    region text NOT NULL,
			    total  int
			) PARTITION BY LIST (region)`, f.schema)
		f.exec(t, `
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
			    FOR VALUES IN ('eu')
			    PARTITION BY HASH (total)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.orders_eu_h0 PARTITION OF %[1]s.orders_eu FOR VALUES WITH (MODULUS 2, REMAINDER 0)`, f.schema)
		f.exec(t, `CREATE TABLE %[1]s.orders_eu_h1 PARTITION OF %[1]s.orders_eu FOR VALUES WITH (MODULUS 2, REMAINDER 1)`, f.schema)
		f.exec(t, `
			INSERT INTO %s.orders (id, region, total) VALUES
			    (1, 'eu', 7),
			    (2, 'eu', 7)`, f.schema)
		stmt := fmt.Sprintf("CREATE UNIQUE INDEX orders_total_uq ON %s.orders (region, total)", f.schema)
		subIndex := f.derived(t, "orders_total_uq", "orders_eu")

		_, err := f.buildErr(t, "orders", stmt)

		unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		assert.Empty(t, unwound.Remaining)
		assert.Contains(t, unwound.Removed, pgx.Identifier{f.schema, subIndex}.Sanitize())
		for _, table := range []string{"orders", "orders_eu", "orders_eu_h0", "orders_eu_h1"} {
			assert.Empty(t, f.indexesOn(t, table), "%s keeps no index of the stopped build", table)
		}
	})
}

// The parent's index is dropped under ACCESS EXCLUSIVE on every table in the
// tree, each wait bounded by the pool's lock_timeout. A session that holds a
// partition the build never reached keeps that lock from being granted: the
// unwind reports the lock budget, typed, names the parent's index as what
// remains, and still removes the failed build's invalid index, which needs no
// lock on that partition. Once the session is gone, a rerun over the same
// rows stops and unwinds again, and this time nothing remains.
func TestBuildPartitionedIndexNamesWhatRemainsWhenItsUnwindIsLockedOut(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.regionsWithDuplicateUS(t)
		stmt := fmt.Sprintf("CREATE UNIQUE INDEX orders_total_uq ON %s.orders (region, total)", f.schema)
		leftover := f.derived(t, "orders_total_uq", "orders_us")

		holder, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		released := false
		release := func() {
			if !released {
				released = true
				require.NoError(t, holder.Rollback(context.WithoutCancel(t.Context())))
			}
		}
		t.Cleanup(release)
		_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.orders_ap IN ACCESS SHARE MODE`, f.schema))
		require.NoError(t, err)

		_, err = f.buildErr(t, "orders", stmt)

		assert.Equal(t, executor.CodeDataFault, executor.OutcomeCode(err), "the rows still name the outcome")
		unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		budget, ok := errors.AsType[*executor.BudgetError](unwound.Unwind)
		require.True(t, ok, "the held partition runs the drop out of its lock budget: %v", unwound.Unwind)
		assert.Equal(t, executor.CauseLock, budget.Cause)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "orders_total_uq"}.Sanitize()}, unwound.Remaining)
		assert.Equal(t, []string{pgx.Identifier{f.schema, leftover}.Sanitize()}, unwound.Removed)
		parent, ok := f.indexesOn(t, "orders")["orders_total_uq"]
		require.True(t, ok, "the parent's index remains, as the error says")
		assert.False(t, parent.valid)
		assert.Equal(t, []string{f.derived(t, "orders_total_uq", "orders_eu")}, f.attachedTo(t, "orders_eu", "orders_total_uq"))
		assert.Empty(t, f.indexesOn(t, "orders_us"), "the failed build's invalid index is removed")

		release()

		_, err = f.buildErr(t, "orders", stmt)

		unwound, ok = errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "the rerun stops on the same rows and unwinds: %v", err)
		assert.Empty(t, unwound.Remaining)
		for _, table := range []string{"orders", "orders_eu", "orders_us", "orders_ap"} {
			assert.Empty(t, f.indexesOn(t, table), "%s keeps no index of the stopped build", table)
		}
	})
}

// An index the build adopted from a partition was there before the build
// and is attached, not copied: dropping the parent's index would drop it
// with it. The unwind refuses to, says why, and names the parent's index as
// what remains; the adopted index stays attached and the failed build's
// invalid index is still removed.
func TestBuildPartitionedIndexKeepsTheParentOverAnAdoptedIndex(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		f := newFixture(t)
		f.regionsWithDuplicateUS(t)
		f.exec(t, `CREATE UNIQUE INDEX orders_eu_own_uq ON %s.orders_eu (region, total)`, f.schema)
		stmt := fmt.Sprintf("CREATE UNIQUE INDEX orders_total_uq ON %s.orders (region, total)", f.schema)

		_, err := f.buildErr(t, "orders", stmt)

		unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err)
		require.True(t, ok, "a unique build stopped by its rows is unwound: %v", err)
		require.ErrorIs(t, unwound.Unwind, executor.ErrPartitionedIndexUnwindUnproven)
		assert.Equal(t, []string{pgx.Identifier{f.schema, "orders_total_uq"}.Sanitize()}, unwound.Remaining)
		assert.Empty(t, f.indexesOn(t, "orders_us"), "the failed build's invalid index is removed")
		assert.Equal(t, []string{"orders_eu_own_uq"}, f.attachedTo(t, "orders_eu", "orders_total_uq"),
			"the adopted index stays attached")
	})
}

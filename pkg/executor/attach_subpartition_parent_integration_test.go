package executor

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online attach of a partition to a parent that is
// itself a partition. The server proves the new partition's bound ANDed
// with the parent's own partition constraint, its bound and every
// ancestor's, so the table's proof carries both; the parent's DEFAULT
// partition is proven against the NOT of the new bound alone.

// ordersByRegionThenDay is a tree two levels deep: orders by region, and its
// 'eu' partition by day, with a DEFAULT partition of its own holding a row
// of March 2027.
const ordersByRegionThenDay = `
	CREATE TABLE %[1]s.orders (
		id bigint NOT NULL,
		region text NOT NULL,
		day date NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
		FOR VALUES IN ('eu')
		PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.orders_eu_rest PARTITION OF %[1]s.orders_eu DEFAULT;
	INSERT INTO %[1]s.orders VALUES (1, 'eu', '2027-03-01');
	CREATE TABLE %[1]s.orders_eu_2027_01 (
		id bigint NOT NULL,
		region text NOT NULL,
		day date NOT NULL
	)`

const attachOrdersEU202701 = `ALTER TABLE %[1]s.orders_eu
	ATTACH PARTITION %[1]s.orders_eu_2027_01
	FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')`

// requireAttachedWithoutScanning runs the online attach of attachSQL under
// parent, which has no DEFAULT partition, on a pool that collects the
// server's debug notices, and requires that the ATTACH found table's
// partition constraint implied and scanned nothing, and that the table
// keeps no proof CHECK.
func (f attachProofFixture) requireAttachedWithoutScanning(t *testing.T, parent, table, attachSQL, wantBound string) {
	t.Helper()
	pool, notices := f.debugPool(t)
	rep, err := f.attachOnlineTo(t, parent, pool, attachSQL, attachFlowOptions, RunStep{})
	require.NoError(t, err)
	assert.True(t, rep.Attached)
	got := notices()
	implied := lastIndex(got, fmt.Sprintf("partition constraint for table %q is implied by existing constraints", table))
	require.GreaterOrEqual(t, implied, 0, "the ATTACH found its partition constraint implied: %q", got)
	for _, n := range got[implied:] {
		assert.False(t, strings.HasPrefix(n, "verifying table"), "the attach scanned a table: %s", n)
	}
	assert.Equal(t, wantBound, f.partitionBound(t, table))
	assert.Empty(t, f.proofConstraints(t, table))
}

// A partition of orders_eu by day, beside orders_eu's DEFAULT partition:
// the table's proof is orders_eu's constraint (region = 'eu') ANDed with the
// January bound, and the DEFAULT partition's is NOT of the January bound
// alone, so the ATTACH scans neither. A row inserted through the root then
// lands in the new partition.
func TestAttachPartitionOnlineAttachesUnderASubPartitionedParentWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersByRegionThenDay)
		f.exec(t, `INSERT INTO %[1]s.orders_eu_2027_01 VALUES (2, 'eu', '2027-01-15')`)

		f.requireAttachesWithoutAScan(t, "orders_eu", "orders_eu_2027_01", "orders_eu_rest", attachOrdersEU202701,
			"FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')")

		var landed string
		require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(`INSERT INTO %s.orders VALUES (3, 'eu', '2027-01-20')
			RETURNING tableoid::regclass::text`, pgx.Identifier{f.schema}.Sanitize())).Scan(&landed))
		assert.Equal(t, f.schema+".orders_eu_2027_01", landed)
	})
}

// A row of region 'us' dated in January fits the new bound but not
// orders_eu's own constraint, so the plain ATTACH would refuse it after
// scanning the table under ACCESS EXCLUSIVE. The table's proof carries that
// constraint, so its VALIDATE finds the row while writes go on: the run
// stops with the proof violation, typed, and nothing is attached.
func TestAttachPartitionOnlineUnderASubPartitionedParentStopsOnARowOutsideTheParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersByRegionThenDay)
		f.exec(t, `INSERT INTO %[1]s.orders_eu_2027_01 VALUES (2, 'us', '2027-01-15')`)

		_, err := f.attachOnlineTo(t, "orders_eu", f.pool, attachOrdersEU202701, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "want an *AttachProofViolationError, got %v", err)
		assert.Equal(t, "orders_eu_2027_01", violation.Table)
		assert.Equal(t, AttachProofViolationBound, violation.Kind)
		assert.True(t, violation.ParentIsPartition, "the row may lie outside orders_eu's own constraint")
		assert.Equal(t, CodeDataFault, OutcomeCode(err))
		assert.Empty(t, f.partitionBound(t, "orders_eu_2027_01"))
	})
}

// events_other is the DEFAULT partition of events, so its own partition
// constraint is the NOT of events_2026's bound. The table's proof carries
// that NOT, and the attach under events_other scans nothing.
func TestAttachPartitionOnlineAttachesUnderAParentThatIsADefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				day date NOT NULL,
				region text
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.events_other PARTITION OF %[1]s.events
				DEFAULT
				PARTITION BY LIST (region);
			CREATE TABLE %[1]s.events_other_eu (
				day date NOT NULL,
				region text
			);
			INSERT INTO %[1]s.events_other_eu VALUES ('2030-01-01', 'eu')`)

		f.requireAttachedWithoutScanning(t, "events_other", "events_other_eu", `ALTER TABLE %[1]s.events_other
			ATTACH PARTITION %[1]s.events_other_eu
			FOR VALUES IN ('eu')`,
			"FOR VALUES IN ('eu')")
	})
}

// Three levels: events by day, then region, then kind. The parent's
// constraint is the AND of both ancestors' bounds, and the attach of a leaf
// under the third level scans nothing.
func TestAttachPartitionOnlineAttachesThreeLevelsDownWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				day date NOT NULL,
				region text NOT NULL,
				kind int NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')
				PARTITION BY LIST (region);
			CREATE TABLE %[1]s.events_2027_eu PARTITION OF %[1]s.events_2027
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (kind);
			CREATE TABLE %[1]s.events_2027_eu_low (
				day date NOT NULL,
				region text NOT NULL,
				kind int NOT NULL
			);
			INSERT INTO %[1]s.events_2027_eu_low VALUES ('2027-06-01', 'eu', 3)`)

		f.requireAttachedWithoutScanning(t, "events_2027_eu", "events_2027_eu_low", `ALTER TABLE %[1]s.events_2027_eu
			ATTACH PARTITION %[1]s.events_2027_eu_low
			FOR VALUES FROM (0) TO (10)`,
			"FOR VALUES FROM (0) TO (10)")
	})
}

// orders_eu's DEFAULT partition holds what none of orders_eu's own
// partitions does, and only rows of region 'eu': the server's DEFAULT
// constraint is orders_eu's constraint ANDed with the NOT of the January
// bound. The table's proof carries both, so the ATTACH scans nothing.
func TestAttachPartitionOnlineAttachesADefaultPartitionUnderASubPartitionedParentWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_eu_2027_01 PARTITION OF %[1]s.orders_eu
				FOR VALUES FROM ('2027-01-01') TO ('2027-02-01');
			CREATE TABLE %[1]s.orders_eu_rest (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			);
			INSERT INTO %[1]s.orders_eu_rest VALUES (1, 'eu', '2027-03-01')`)

		f.requireDefaultAttachedWithoutAScan(t, "orders_eu", "orders_eu_rest", `ALTER TABLE %[1]s.orders_eu
			ATTACH PARTITION %[1]s.orders_eu_rest
			DEFAULT`)
	})
}

// A row of region 'us' outside the January bound fits orders_eu's DEFAULT
// partition by the bound alone, but not orders_eu's own constraint. The
// table's proof carries that constraint, so its VALIDATE finds the row
// while writes go on, and nothing is attached.
func TestAttachPartitionOnlineDefaultUnderASubPartitionedParentStopsOnARowOutsideTheParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_eu_rest (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			);
			INSERT INTO %[1]s.orders_eu_rest VALUES (1, 'us', '2027-03-01')`)

		_, err := f.attachOnlineTo(t, "orders_eu", f.pool, `ALTER TABLE %[1]s.orders_eu
			ATTACH PARTITION %[1]s.orders_eu_rest
			DEFAULT`, attachFlowOptions, RunStep{})
		violation, ok := errors.AsType[*AttachProofViolationError](err)
		require.True(t, ok, "want an *AttachProofViolationError, got %v", err)
		assert.Equal(t, "orders_eu_rest", violation.Table)
		assert.Equal(t, AttachProofViolationBound, violation.Kind)
		assert.True(t, violation.DefaultBound)
		assert.True(t, violation.ParentIsPartition, "the row may lie outside orders_eu's own constraint")
		assert.Equal(t, CodeDataFault, OutcomeCode(err))
		assert.Empty(t, f.partitionBound(t, "orders_eu_rest"))
	})
}

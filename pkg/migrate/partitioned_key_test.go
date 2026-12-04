package migrate

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A stopped partitioned key build is a refusal only when nothing was
// executed. The shape refusals and the partition key check come before the
// build touches anything, so they always are. The parent, nullable column,
// and sub-partition checks are refusals while the build has changed nothing,
// and failed verdicts once it has: once a partition has the key, or once a
// partition's index build began, since that build commits before the
// partition's constraint does and a column can lose NOT NULL in between.
// Every other stop, such as a name an occupant holds on a partition, is a
// failed verdict carrying its code.
func TestPartitionedKeyRefusalVerdictRefusesOnlyWhatRanNothing(t *testing.T) {
	st, err := statement.ParseOne("ALTER TABLE billing.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id, placed_at)")
	require.NoError(t, err)
	none := executor.PartitionedKeyReport{}
	oneLeaf := executor.PartitionedKeyReport{Leaves: []executor.PartitionKeyResult{{Table: "orders_2026", Action: executor.PartitionKeyBuilt}}}
	indexBuilt := executor.PartitionedKeyReport{Changed: true}

	for _, tc := range []struct {
		name  string
		err   error
		rep   executor.PartitionedKeyReport
		class verdict.Class
	}{
		{"an unnamed key", fmt.Errorf("%w: no name", executor.ErrPartitionedKeyUnsupportedShape), oneLeaf, verdict.ClassCapabilityBoundary},
		{"not a key", executor.ErrNotAddKeyConstraint, none, verdict.ClassCapabilityBoundary},
		{"a key missing a partition key column", &executor.UniqueIndexPartitionKeyError{Index: "billing.orders_pkey"}, none, verdict.ClassByDesign},
		{"a parent conflict before any partition", fmt.Errorf("billing.orders: %w", executor.ErrPartitionedKeyParentConflict), none, verdict.ClassEnvironmental},
		{"a nullable column before any partition", fmt.Errorf("billing.orders: %w", executor.ErrPartitionedKeyNullableColumn), none, verdict.ClassEnvironmental},
		{"a sub-partition before any partition", fmt.Errorf("billing.orders: %w", executor.ErrPartitionedKeySubPartitioned), none, verdict.ClassCapabilityBoundary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, refused := partitionedKeyRefusalVerdict(st, tc.err, tc.rep)
			require.True(t, refused)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, tc.class, v.Class)
			assert.Equal(t, "billing.orders", v.Table)
			assert.Contains(t, v.Detail, "nothing was executed")
		})
	}

	for _, tc := range []struct {
		name string
		err  error
		rep  executor.PartitionedKeyReport
	}{
		{"a sub-partition after a partition got its key", executor.ErrPartitionedKeySubPartitioned, oneLeaf},
		{"a parent conflict after a partition got its key", executor.ErrPartitionedKeyParentConflict, oneLeaf},
		{"a nullable column after a partition's index was built", executor.ErrPartitionedKeyNullableColumn, indexBuilt},
		{"a name taken on a partition", executor.ErrPartitionedKeyNameTaken, none},
		{"a conflicting partition key", executor.ErrPartitionedKeyConflict, none},
		{"a foreign table partition", executor.ErrForeignTablePartition, none},
		{"partitions that kept appearing", executor.ErrPartitionedKeyUnsettled, oneLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, refused := partitionedKeyRefusalVerdict(st, tc.err, tc.rep)
			assert.False(t, refused)
		})
	}
}

// The failed verdict carries the executor's code and never claims what the
// error cannot prove: earlier steps may have committed, so it says how to
// find out and that the same statement resumes.
func TestPartitionedKeyFailureVerdictCarriesTheCode(t *testing.T) {
	st, err := statement.ParseOne("ALTER TABLE billing.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id, placed_at)")
	require.NoError(t, err)

	for err, code := range map[error]executor.Code{
		fmt.Errorf("billing.orders_2026: %w", executor.ErrPartitionedKeyNameTaken): executor.CodePartitionedKeyNameTaken,
		fmt.Errorf("billing.orders_2026: %w", executor.ErrPartitionedKeyConflict):  executor.CodePartitionedKeyConflict,
		fmt.Errorf("billing.orders: %w", executor.ErrPartitionedKeyUnsettled):      executor.CodePartitionedKeyUnsettled,
		fmt.Errorf("billing.orders: %w", executor.ErrPartitionedKeySubPartitioned): executor.CodePartitionedKeySubPartitioned,
	} {
		v := partitionedKeyFailureVerdict(st, err, 1)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(code), v.Code)
		assert.Contains(t, v.Detail, "steps before the stop may have committed")
		assert.Contains(t, v.Detail, "inspect the constraints and indexes of billing.orders and its partitions")
		assert.Contains(t, v.Detail, "run the same statement again")
	}

	unknown := partitionedKeyFailureVerdict(st, &executor.CommitOutcomeUnknownError{}, 1)
	assert.Contains(t, unknown.Detail, "outcome unknown: a COMMIT did not return success")
}

// A partition whose duplicate rows break its unique build stops the key
// build with a data-fault verdict whose partitioned_index_fault names the
// partition and the invalid index the failed build left on it, resumable once
// the rows are corrected. The key build adds nothing to the parent before its
// last step and removes nothing it made, so the fault is not unwound and
// names nothing remaining, and the detail says the earlier partitions keep
// their constraints. An invalid index the run could not prove its own is
// placed on no table and is not resumable.
func TestPartitionedKeyFailureVerdictNamesThePartitionOfADataFault(t *testing.T) {
	st, err := statement.ParseOne("ALTER TABLE billing.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id, placed_at)")
	require.NoError(t, err)
	build := &pgconn.PgError{Code: "23505", Message: `could not create unique index "orders_2026_02_pkey"`}
	failed := func(cleanup error) error {
		return fmt.Errorf("build the key index of partition billing.orders_2026_02: %w", &executor.InvalidIndexError{
			Schema: "billing", Index: "orders_2026_02_pkey", Table: "orders_2026_02", Build: build, Cleanup: cleanup,
		})
	}

	t.Run("own leftover", func(t *testing.T) {
		v := partitionedKeyFailureVerdict(st, failed(executor.ErrBuildLeftInvalidIndex), 1)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.False(t, v.Abandoned, "no copy-and-swap run was abandoned")
		assert.Zero(t, v.FailedStep, "the key build is not a lone concurrent index build")
		assert.Equal(t, &verdict.PartitionedIndexFault{
			Build:     verdict.PartitionedBuildKey,
			Index:     `"billing"."orders_2026_02_pkey"`,
			Partition: `"billing"."orders_2026_02"`,
			Resumable: true,
		}, v.PartitionedIndexFault)
		assert.Equal(t, `the rows of partition "billing"."orders_2026_02" violate index "billing"."orders_2026_02_pkey", `+
			"so its concurrent build failed and every rerun meets the same rows until they are corrected; "+
			"the partitioned key build stopped there, leaving the partitions that got the key before the stop with their constraints, "+
			"billing.orders without the key, so a partition created later inherits nothing, and the partitions after it not yet reached by this run, "+
			`and "billing"."orders_2026_02_pkey" invalid on "billing"."orders_2026_02" with no constraint — correct the rows, then run the same statement again: `+
			"it drops that invalid index, builds it again, and resumes from the partitions that have the key, "+
			"and a later partition whose rows break the key stops it the same way", v.Detail)
	})
	t.Run("a leftover not proven this run's own", func(t *testing.T) {
		v := partitionedKeyFailureVerdict(st, failed(executor.ErrAbandonmentUnproven), 1)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexFault{Build: verdict.PartitionedBuildKey, Index: `"billing"."orders_2026_02_pkey"`}, v.PartitionedIndexFault,
			"the leftover is placed on no table the run did not prove, and is inspected before a rerun")
		assert.Contains(t, v.Detail, unprovenInvalidIndexLeftover)
		assert.NotContains(t, v.Detail, "orders_2026_02\"", "no partition is named for an index the run did not prove its own")
	})
	// The first partition the build reached held the duplicates, so no
	// partition got the key, and the detail does not point at constraints
	// that are not there.
	t.Run("the first partition stopped it", func(t *testing.T) {
		v := partitionedKeyFailureVerdict(st, failed(executor.ErrBuildLeftInvalidIndex), 0)
		assert.Contains(t, v.Detail, "leaving no partition with the key, since it stopped on the first partition it reached, billing.orders without the key")
		assert.NotContains(t, v.Detail, "the partitions that got the key before the stop")
	})
}

// The partition and index a tool acts on are quoted identifiers, so a name
// that needs quoting reaches the field as DROP INDEX CONCURRENTLY takes it,
// with its embedded quotes doubled.
func TestPartitionedKeyFailureVerdictQuotesAPartitionNameThatNeedsIt(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE "Billing Co"."Orders" ADD CONSTRAINT orders_pkey PRIMARY KEY (id, placed_at)`)
	require.NoError(t, err)
	build := &pgconn.PgError{Code: "23505", Message: "could not create unique index"}
	v := partitionedKeyFailureVerdict(st, fmt.Errorf("build the key index: %w", &executor.InvalidIndexError{
		Schema: "Billing Co", Index: `Orders "Feb"_pkey`, Table: `Orders "Feb"`, Build: build, Cleanup: executor.ErrBuildLeftInvalidIndex,
	}), 1)
	require.NotNil(t, v.PartitionedIndexFault)
	assert.Equal(t, `"Billing Co"."Orders ""Feb"""`, v.PartitionedIndexFault.Partition)
	assert.Equal(t, `"Billing Co"."Orders ""Feb""_pkey"`, v.PartitionedIndexFault.Index)
}

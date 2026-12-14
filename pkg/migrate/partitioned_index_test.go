package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A partitioned index build that stops reports a failed verdict whose detail
// never claims what the error cannot prove. A name collision can come before
// anything is created, and a foreign-table partition can be found on a later
// catalog read after indexes committed, so every stop says earlier steps may
// have committed and tells the operator to inspect and rerun, whichever error
// stopped it. A permanent cause also tells the operator to fix it first,
// since a rerun fails the same way until then. An unknown commit outcome says so in its own words.
func TestPartitionedIndexFailureVerdictClaimsOnlyWhatTheErrorProves(t *testing.T) {
	st, err := statement.ParseOne("CREATE INDEX orders_total_idx ON billing.orders (total)")
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"a name collision", executor.ErrPartitionedIndexNameTaken, true},
		{"a foreign-table partition", executor.ErrForeignTablePartition, true},
		{"a table that is not partitioned", executor.ErrNotPartitionedTable, true},
		{"a pool that is too small", executor.ErrPoolTooSmall, true},
		{"a lock session the pool cannot see", executor.ErrTableLockUnconfirmed, true},
		{"a budget that ran out", &executor.BudgetError{Cause: executor.CauseLock}, false},
		{"a wrapped database error", fmt.Errorf("read the partitions: %w", errors.New("connection reset")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := partitionedIndexFailureVerdict(st, tc.err)
			assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
			assert.Equal(t, "billing.orders", v.Table)
			assert.Nil(t, v.PartitionedIndexFault, "no partition's rows stopped the build")
			assert.Contains(t, v.Detail, "steps before the stop may have committed")
			assert.Contains(t, v.Detail, "inspect the indexes of billing.orders and its partitions")
			assert.Contains(t, v.Detail, "run the same statement again")
			assert.NotContains(t, v.Detail, "before it created anything", "the error does not prove nothing was created")
			assert.NotContains(t, v.Detail, "remain,", "the error does not prove what remains")
			if tc.permanent {
				assert.Contains(t, v.Detail, "fix the cause the error names", "a permanent cause fails a rerun the same way")
				assert.Contains(t, v.Detail, "("+v.Code+")")
			} else {
				assert.NotContains(t, v.Detail, "fix the cause")
			}
		})
	}

	t.Run("an unknown commit outcome", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.CommitOutcomeUnknownError{})
		assert.Contains(t, v.Detail, "outcome unknown: a COMMIT did not return success")
		assert.Contains(t, v.Detail, "inspect the indexes of billing.orders and its partitions")
	})
}

// A partition whose rows break a unique index stops the build with a
// data-fault verdict whose partitioned_index_fault names the partition and
// the invalid index the failed build left on it, resumable once the rows are
// corrected. An invalid index the run could not prove its own is placed on
// no table and is not resumable: it gets the investigation steps the plain
// build gives.
func TestPartitionedIndexFailureVerdictNamesThePartitionOfADataFault(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	build := &pgconn.PgError{Code: "23505", Message: `could not create unique index "orders_id_uq_p16397"`}
	failed := func(cleanup error) error {
		return fmt.Errorf("build the index of partition billing.orders_2026_02: %w", &executor.InvalidIndexError{
			Schema: "billing", Index: "orders_id_uq_p16397", Table: "orders_2026_02", Build: build, Cleanup: cleanup,
		})
	}

	t.Run("own leftover", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, failed(executor.ErrBuildLeftInvalidIndex))
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexFault{
			Index:     `"billing"."orders_id_uq_p16397"`,
			Partition: `"billing"."orders_2026_02"`,
			Resumable: true,
		}, v.PartitionedIndexFault)
	})
	t.Run("a leftover not proven this run's own", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, failed(executor.ErrAbandonmentUnproven))
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexFault{Index: `"billing"."orders_id_uq_p16397"`}, v.PartitionedIndexFault,
			"the leftover is placed on no table the run did not prove, and is inspected before a rerun")
	})
}

// A unique build stopped by a partition's rows removes what it made. When
// nothing remains, partitioned_index_fault says unwound, still resumable, and
// the detail says nothing is left for a later partition to inherit. When the
// removal was locked out, the fault names what remains and the detail says a
// later partition gets a copy of it.
func TestPartitionedIndexFailureVerdictSaysWhatAUniqueBuildRemoved(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	fault := fmt.Errorf("build the index of partition billing.orders_2026_02: %w", &executor.InvalidIndexError{
		Schema: "billing", Index: "orders_id_uq_p16397", Table: "orders_2026_02",
		Build:   &pgconn.PgError{Code: "23505", Message: `could not create unique index "orders_id_uq_p16397"`},
		Cleanup: executor.ErrBuildLeftInvalidIndex,
	})

	t.Run("nothing remains", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexUnwindError{
			Fault:   fault,
			Removed: []string{`"billing"."orders_id_uq"`, `"billing"."orders_id_uq_p16397"`},
		})
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexFault{
			Index:     `"billing"."orders_id_uq_p16397"`,
			Partition: `"billing"."orders_2026_02"`,
			Resumable: true,
			Unwound:   true,
		}, v.PartitionedIndexFault)
		assert.Contains(t, v.Detail, "removed every index it had made")
		assert.Contains(t, v.Detail, "so no partition created later inherits it")
		assert.Contains(t, v.Detail, "builds the index from the beginning")
		assert.NotContains(t, v.Detail, "leaving the index of billing.orders invalid")
		assert.Nil(t, v.PartitionedIndexCleanup, "the data fault keeps its own field")
	})
	t.Run("the parent's index remains", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexUnwindError{
			Fault:     fault,
			Removed:   []string{`"billing"."orders_id_uq_p16397"`},
			Remaining: []string{`"billing"."orders_id_uq"`},
			Unwind:    &executor.BudgetError{Cause: executor.CauseLock},
		})
		assert.Equal(t, string(executor.CodeDataFault), v.Code, "the rows, not the lock, name the outcome")
		assert.Equal(t, &verdict.PartitionedIndexFault{
			Index:     `"billing"."orders_id_uq_p16397"`,
			Partition: `"billing"."orders_2026_02"`,
			Resumable: true,
			Remaining: []string{`"billing"."orders_id_uq"`},
		}, v.PartitionedIndexFault)
		assert.Contains(t, v.Detail, `could not remove every index it had made, and the returned error says why: "billing"."orders_id_uq" remain`)
		assert.Contains(t, v.Detail, "gets a valid copy of each partitioned index among them")
		assert.Contains(t, v.Detail, "correct the rows, then run the same statement again")
		assert.Nil(t, v.PartitionedIndexCleanup, "the data fault names what remains in its own field")
	})
}

// A build its caller stopped is coded cancelled-by-caller, and the detail
// names the parent's index the build removed, each index it left with the
// DROP INDEX that removes it, and that a rerun resumes.
func TestPartitionedIndexFailureVerdictNamesWhatACancelRemovedAndLeft(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	stopped := fmt.Errorf("build the index of partition billing.orders_2026_02: %w: %w", executor.ErrCancelledByCaller, context.Canceled)

	t.Run("removed", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexCancelError{Err: stopped, Cause: context.Canceled,
			Removed: []string{`"billing"."orders_id_uq"`}})
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
		assert.Contains(t, v.Detail, "the caller stopped the partitioned index build before it finished")
		assert.Contains(t, v.Detail, `it removed "billing"."orders_id_uq"`)
		assert.Contains(t, v.Detail, "run the same statement again to resume")
		assert.NotContains(t, v.Detail, "it left index")
		assert.Equal(t, &verdict.PartitionedIndexCleanup{Removed: []string{`"billing"."orders_id_uq"`}}, v.PartitionedIndexCleanup)
		assert.Nil(t, v.PartitionedIndexFault, "a stop is not a data fault, so the verdict stays off its correct-the-rows route")
	})
	t.Run("left", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexCancelError{Err: stopped, Cause: context.Canceled,
			Remaining: []string{`"billing"."orders_id_uq"`},
			Leftovers: []executor.PartitionedIndexLeftover{
				{Schema: "billing", Index: "orders_id_uq", Table: "orders", OID: 16390, Partitioned: true, Drop: `DROP INDEX "billing"."orders_id_uq"`},
			},
			Unwind: context.DeadlineExceeded})
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
		assert.Contains(t, v.Detail, `it left index "billing"."orders_id_uq" on "billing"."orders"`)
		assert.Contains(t, v.Detail, `to back out, run DROP INDEX "billing"."orders_id_uq"`)
		assert.Equal(t, &verdict.PartitionedIndexCleanup{Remaining: []verdict.PartitionedIndexLeftover{
			{Index: `"billing"."orders_id_uq"`, Table: `"billing"."orders"`, Drop: `DROP INDEX "billing"."orders_id_uq"`},
		}}, v.PartitionedIndexCleanup)
	})
	t.Run("from outside", func(t *testing.T) {
		outside := fmt.Errorf("build the index of partition billing.orders_2026_02: %w", executor.ErrCancelledExternally)
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexCancelError{Err: outside,
			Removed:   []string{`"billing"."orders_id_uq"`},
			Remaining: []string{`"billing"."orders_2026_q1_id_uq"`},
			Leftovers: []executor.PartitionedIndexLeftover{
				{Schema: "billing", Index: "orders_2026_q1_id_uq", Table: "orders_2026_q1", OID: 16392, Partitioned: true, Drop: `DROP INDEX "billing"."orders_2026_q1_id_uq"`},
			}})
		assert.Equal(t, string(executor.CodeCancelledExternally), v.Code)
		assert.Contains(t, v.Detail, "cancelled from outside it (Tracker.CancelBuild or pg_cancel_backend)")
		assert.Contains(t, v.Detail, `it removed "billing"."orders_id_uq"`)
		assert.Contains(t, v.Detail, `run DROP INDEX "billing"."orders_2026_q1_id_uq"`)
		assert.Contains(t, v.Detail, "run the same statement again to resume")
		assert.Equal(t, &verdict.PartitionedIndexCleanup{
			Removed: []string{`"billing"."orders_id_uq"`},
			Remaining: []verdict.PartitionedIndexLeftover{
				{Index: `"billing"."orders_2026_q1_id_uq"`, Table: `"billing"."orders_2026_q1"`, Drop: `DROP INDEX "billing"."orders_2026_q1_id_uq"`},
			},
		}, v.PartitionedIndexCleanup)
	})
	t.Run("a build that was not unique", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexCancelError{Err: stopped, Cause: context.Canceled})
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
		assert.Nil(t, v.PartitionedIndexCleanup, "nothing removed and nothing tracked left, so no field")
	})
}

// A build whose table lock was lost is coded invariant-violation, and the
// detail names each index it left with the statement that removes it, and
// says it dropped nothing.
func TestPartitionedIndexFailureVerdictNamesWhatALostLockLeft(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	lockLost := fmt.Errorf("%w (LK-1): %w: keepalive failed", executor.ErrInvariantViolation, dbconn.ErrTableLockLost)
	v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexLockLostError{Err: lockLost,
		Leftovers: []executor.PartitionedIndexLeftover{
			{Schema: "billing", Index: "orders_id_uq", Table: "orders", OID: 16390, Partitioned: true, Drop: `DROP INDEX "billing"."orders_id_uq"`},
			{Schema: "billing", Index: "orders_id_uq_p16397", Table: "orders_2026_02", OID: 16401, Drop: `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`},
		}})
	assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
	assert.Contains(t, v.Detail, "dropped nothing")
	assert.Contains(t, v.Detail, `it left index "billing"."orders_id_uq" on "billing"."orders"; to back out, run DROP INDEX "billing"."orders_id_uq"`)
	assert.Contains(t, v.Detail, `run DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`)
	assert.Nil(t, v.PartitionedIndexFault)
	assert.Equal(t, &verdict.PartitionedIndexCleanup{Remaining: []verdict.PartitionedIndexLeftover{
		{Index: `"billing"."orders_id_uq"`, Table: `"billing"."orders"`, Drop: `DROP INDEX "billing"."orders_id_uq"`},
		{Index: `"billing"."orders_id_uq_p16397"`, Table: `"billing"."orders_2026_02"`, Drop: `DROP INDEX CONCURRENTLY "billing"."orders_id_uq_p16397"`},
	}}, v.PartitionedIndexCleanup, "the lost lock drops nothing, so nothing is removed and every leftover is named")

	t.Run("read-back failed", func(t *testing.T) {
		v := partitionedIndexFailureVerdict(st, &executor.PartitionedIndexLockLostError{Err: lockLost,
			Leftovers: []executor.PartitionedIndexLeftover{
				{Schema: "billing", Index: "orders_id_uq", Table: "orders", OID: 16390, Partitioned: true, Drop: `DROP INDEX "billing"."orders_id_uq"`},
			},
			ReadBack: errors.New("conn closed")})
		require.NotNil(t, v.PartitionedIndexCleanup)
		assert.True(t, v.PartitionedIndexCleanup.Unverified, "the detail says some may be gone; the field says the same")
		assert.Contains(t, v.Detail, "may already be gone")
	})
}

// The documented routing rule for a failed data-fault verdict
// (docs/schemabot-integration.md, "When to start over rather than resume")
// keys on three fields: abandoned (a copy-and-swap run the engine discarded:
// rerun as written), failed_step (a native concurrent build: drop its
// leftover, rerun), and partitioned_index_fault (a partitioned index build:
// correct the rows, rerun, and the rerun resumes the build); a data-fault
// verdict with none of them is a copy-and-swap run whose abandon did not
// finish, the one that starts over with --restart. The partitioned build's
// verdict, read back from its JSON as an adapter reads it, lands on "correct
// the rows, rerun" and never on the restart branch.
func TestPartitionedIndexDataFaultRoutesToFixTheRowsAndRerun(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	v := partitionedIndexFailureVerdict(st, fmt.Errorf("build the index of partition billing.orders_2026_02: %w", &executor.InvalidIndexError{
		Schema: "billing", Index: "orders_id_uq_p16397", Table: "orders_2026_02",
		Build:   &pgconn.PgError{Code: "23505", Message: `could not create unique index "orders_id_uq_p16397"`},
		Cleanup: executor.ErrBuildLeftInvalidIndex,
	}))
	js, err := v.JSON()
	require.NoError(t, err)
	var decoded verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))

	assert.Equal(t, string(executor.CodeDataFault), decoded.Code)
	assert.False(t, decoded.Abandoned, "not a copy-and-swap run the engine discarded")
	assert.Zero(t, decoded.FailedStep, "not a native concurrent build's sequence step")
	require.NotNil(t, decoded.PartitionedIndexFault, "the marker that keeps the verdict off the --restart branch")
	assert.True(t, decoded.PartitionedIndexFault.Resumable, "correct the rows, then the same statement resumes the build")
	assert.Equal(t, `"billing"."orders_2026_02"`, decoded.PartitionedIndexFault.Partition)
	assert.Equal(t, `"billing"."orders_id_uq_p16397"`, decoded.PartitionedIndexFault.Index)
}

// The detail is rendered from the typed fault, so it names the same
// partition and index the field carries, and advises a rerun only when the
// fault is resumable. A resumable detail also says what the stop left: the
// failed build's invalid index on the partition, not on the parent, and
// partitions the run has not reached yet, any of which can stop a rerun.
func TestPartitionedIndexDataFaultDetailRendersTheFault(t *testing.T) {
	resumable := partitionedIndexDataFaultDetail("billing.orders", &verdict.PartitionedIndexFault{
		Index: `"billing"."orders_id_uq_p16397"`, Partition: `"billing"."orders_2026_02"`, Resumable: true,
	})
	assert.Contains(t, resumable, `the rows of partition "billing"."orders_2026_02" violate index "billing"."orders_id_uq_p16397"`)
	assert.Contains(t, resumable, "correct the rows, then run the same statement again")
	assert.Contains(t, resumable, `"billing"."orders_id_uq_p16397" invalid on "billing"."orders_2026_02"`)
	assert.Contains(t, resumable, "the partitions after it not yet reached by this run")
	assert.Contains(t, resumable, "every rerun meets the same rows until they are corrected")

	unproven := partitionedIndexDataFaultDetail("billing.orders", &verdict.PartitionedIndexFault{Index: `"billing"."orders_id_uq_p16397"`})
	assert.Contains(t, unproven, `violate index "billing"."orders_id_uq_p16397"`)
	assert.Contains(t, unproven, "inspect it before any removal")
	assert.NotContains(t, unproven, "run the same statement again")
}

// PostgreSQL lets a partition live in another schema than its parent. The
// fault names the partition and its index by the partition's own schema,
// which the failed build's error carries, never by the parent's.
func TestPartitionedIndexFailureVerdictNamesAPartitionInAnotherSchema(t *testing.T) {
	st, err := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, err)
	v := partitionedIndexFailureVerdict(st, fmt.Errorf("build the index of partition archive.orders_2026_02: %w", &executor.InvalidIndexError{
		Schema: "archive", Index: "orders_id_uq_p16397", Table: "orders_2026_02",
		Build:   &pgconn.PgError{Code: "23505", Message: `could not create unique index "orders_id_uq_p16397"`},
		Cleanup: executor.ErrBuildLeftInvalidIndex,
	}))
	assert.Equal(t, string(executor.CodeDataFault), v.Code)
	assert.Equal(t, "billing.orders", v.Table, "the verdict's table is the parent the statement named")
	assert.Equal(t, &verdict.PartitionedIndexFault{
		Index:     `"archive"."orders_id_uq_p16397"`,
		Partition: `"archive"."orders_2026_02"`,
		Resumable: true,
	}, v.PartitionedIndexFault)
}

// A rerun whose recovery of a partition's invalid index meets another
// backend still building it fails with an *InvalidIndexError that names the
// partition, but its code is invalid-index-build-in-flight, not data-fault:
// the rows are not at fault, so the verdict carries no partitioned fault.
func TestPartitionedIndexDataFaultLeavesAnInFlightBuildAlone(t *testing.T) {
	err := fmt.Errorf("recover the invalid index billing.orders_id_uq_p16397 on partition billing.orders_2026_02: %w", &executor.InvalidIndexError{
		Schema: "billing", Index: "orders_id_uq_p16397", Table: "orders_2026_02", BuilderPID: 4242,
		Cleanup: executor.ErrInvalidIndexBuildInFlight,
	})
	st, parseErr := statement.ParseOne("CREATE UNIQUE INDEX orders_id_uq ON billing.orders (id, placed_on)")
	require.NoError(t, parseErr)
	v := partitionedIndexFailureVerdict(st, err)
	assert.Equal(t, string(executor.CodeInvalidIndexBuildInFlight), v.Code)
	assert.Nil(t, v.PartitionedIndexFault)
}

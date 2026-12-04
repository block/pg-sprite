package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// partitionedKeyBuild runs an ADD PRIMARY KEY or ADD UNIQUE on a partitioned
// table as the partitioned key build and ends in one verdict. The statement is
// the request itself, not the planner's steps: the substitute the planner made
// for a plain table, a concurrent unique build and ADD CONSTRAINT ... USING
// INDEX, cannot run on a partitioned parent. The partitions are listed when
// the build runs. A failure leaves the partition constraints finished so far;
// running the same statement again resumes from them, and the failed verdict
// says so.
//
// The build's static admission refusals, and the partition key check it makes
// before it touches anything, are refusals with nothing executed. Its other
// catalog refusals (the parent stands in the way, a primary key column allows
// NULL) are refusals only when the build stopped
// before it began a partition's index build or gave any partition the key;
// after that they are failed verdicts, because something committed.
func partitionedKeyBuild(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable,
	st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	logger.Debug("routing an ADD PRIMARY KEY or ADD UNIQUE on a partitioned table to the partitioned key build",
		"table", qualified(st))
	start := time.Now()
	rep, err := executor.AddPartitionedKeyAsStep(ctx, opts.Connection, pool, pt, st.SQL(),
		opts.Budget.Concurrent, opts.runStep(step))
	elapsed := time.Since(start)
	if err != nil {
		if v, refused := partitionedKeyRefusalVerdict(st, err, rep); refused {
			logger.Debug("partitioned key build refused",
				"reason", string(v.Reason), "class", string(v.Class), "elapsed", elapsed)
			return v, nil
		}
		v := partitionedKeyFailureVerdict(st, err, len(rep.Leaves))
		logger.Debug("partitioned key build failed", "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(st), err)
	}
	logger.Debug("partitioned key build committed",
		"table", qualified(st), "constraint", rep.Constraint, "partitions", rep.Partitions,
		"leaves", len(rep.Leaves), "parent_added", rep.ParentAdded, "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    partitionedKeyDetail(rep),
	}, nil
}

// partitionedKeyRefusalVerdict maps a stopped partitioned key build to its
// refusal verdict when the stop belongs to the refusal contract: nothing was
// executed. ok is false for every other stop, which is a failed verdict.
func partitionedKeyRefusalVerdict(st statement.Statement, err error, rep executor.PartitionedKeyReport) (verdict.Verdict, bool) {
	if r, ok := admissionRefusal(err); ok {
		return admissionRefusalVerdict(st, err, r, false), true
	}
	r, ok := partitionedKeyRefusal(err)
	if !ok {
		return verdict.Verdict{}, false
	}
	// A leaf joins the report only once its key constraint exists, and a
	// partition's index build commits before its constraint does, so the
	// build changed nothing only when it reports neither.
	if rep.Changed || len(rep.Leaves) > 0 {
		return verdict.Verdict{}, false
	}
	return admissionRefusalVerdict(st, err, r, false), true
}

// partitionedKeyDetail says what a finished build did, in one sentence.
func partitionedKeyDetail(rep executor.PartitionedKeyReport) string {
	if !rep.ParentAdded {
		return fmt.Sprintf("the table is partitioned and already had constraint %s, adopted on all %d partitions; nothing was changed",
			rep.Constraint, rep.Partitions)
	}
	counts := map[executor.PartitionKeyAction]int{}
	for _, l := range rep.Leaves {
		counts[l.Action]++
	}
	detail := fmt.Sprintf("the table is partitioned, so pg-sprite gave each partition the key constraint online and the parent's ADD CONSTRAINT %s adopted them: "+
		"%d partitions, %d built, %d constrained from an existing index, %d found already constrained",
		rep.Constraint, rep.Partitions,
		counts[executor.PartitionKeyBuilt], counts[executor.PartitionKeyConstrained], counts[executor.PartitionKeyFound])
	// A tree with no sub-partitioned partition reads as it always has.
	if adopted := counts[executor.PartitionKeyAdopted]; adopted > 0 {
		detail += fmt.Sprintf(", %d sub-partitioned given the key by adopting the constraints of the partitions under them", adopted)
	}
	return detail
}

// partitionedKeyFailureVerdict is the failed verdict for a partitioned key
// build that stopped. The build never rolls back what it finished, and the
// error alone does not say how much that was, so the detail claims neither
// that nothing changed nor what remains; it says earlier steps may have
// committed and how to find out, and that running the same statement again
// resumes from whatever the build had finished.
// A lock session that cannot read when it started stops the build before
// its lock is taken, so that detail says the build created nothing.
// A partition whose duplicate rows broke its unique build is named in the
// verdict's PartitionedIndexFault, as the partitioned index build names it,
// marked as the key build's. keyed is how many partitions the run gave the
// key before it stopped.
func partitionedKeyFailureVerdict(st statement.Statement, err error, keyed int) verdict.Verdict {
	v := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.OutcomeCode(err)),
		Statement: st.SQL(),
		Table:     qualified(st),
	}
	if _, commitUnknown := errors.AsType[*executor.CommitOutcomeUnknownError](err); commitUnknown {
		v.Detail = fmt.Sprintf("outcome unknown: a COMMIT did not return success, so whether the last step of the partitioned key build committed "+
			"cannot be established from the client; inspect the constraints and indexes of %s and its partitions, then run the same statement again to resume", v.Table)
		return v
	}
	if errors.Is(err, dbconn.ErrSessionStartHidden) {
		v.Detail = sessionStartHiddenDetail("partitioned key build")
		return v
	}
	if fault, dataFault := partitionedIndexDataFault(err); dataFault {
		fault.Build = verdict.PartitionedBuildKey
		v.PartitionedIndexFault = fault
		v.Detail = partitionedKeyDataFaultDetail(v.Table, fault, keyed)
		return v
	}
	v.Detail = fmt.Sprintf("the partitioned key build stopped before it finished; steps before the stop may have committed, "+
		"so inspect the constraints and indexes of %s and its partitions, then run the same statement again to resume from whatever it had finished", v.Table)
	return v
}

// partitionedKeyDataFaultDetail says what a partitioned key build that
// stopped on one partition's duplicate rows left, for the failed verdict's
// detail: a rerun meets the same rows until they are corrected, so the detail
// names the partition and its index first. The build gives the parent its
// constraint only in its last step, so a stop leaves nothing on the parent
// for a partition created later to inherit, and it removes nothing it made:
// the partitions given the key before the stop keep their constraints, and
// the failed build's invalid unique index stays on its partition with no
// constraint. Partitions are processed one at a time and the build stops at
// the first fault, so the partitions after this one are not reached.
func partitionedKeyDataFaultDetail(table string, fault *verdict.PartitionedIndexFault, keyed int) string {
	if !fault.Resumable {
		return fmt.Sprintf("%s; the partitioned key build stopped there, %s; %s",
			rowsViolateIndex("the rows of a partition", fault.Index), partitionedKeyStoppedLeaves(table, keyed), unprovenInvalidIndexLeftover)
	}
	return fmt.Sprintf("%s; the partitioned key build stopped there, %s, and %s invalid on %s with no constraint — correct the rows, then run the same statement again: "+
		"it drops that invalid index, builds it again, and resumes from the partitions that have the key, and a later partition whose rows break the key stops it the same way",
		rowsViolateIndex("the rows of partition "+fault.Partition, fault.Index), partitionedKeyStoppedLeaves(table, keyed), fault.Index, fault.Partition)
}

// partitionedKeyStoppedLeaves says what a partitioned key build that stopped
// on one partition leaves on the rest of the tree, given how many partitions
// it gave the key before the stop.
func partitionedKeyStoppedLeaves(table string, keyed int) string {
	earlier := "leaving the partitions that got the key before the stop with their constraints"
	if keyed == 0 {
		earlier = "leaving no partition with the key, since it stopped on the first partition it reached"
	}
	return fmt.Sprintf("%s, %s without the key, so a partition created later inherits nothing, "+
		"and the partitions after it not yet reached by this run", earlier, table)
}

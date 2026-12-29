package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// AdmitPlanPartitionedRetypes is the part of desired-state admission for a
// plan that retypes a partitioned table's columns online (execution
// partitioned-retype). The plan routes the statement to the online retype
// from the kinds of the partitioned indexes that read the column; whether
// the retype can carry each partition's index across is a fact about the
// index trees that the retype reads under its table lock when the run
// reaches the statement, after the statements planned ahead of it have
// committed. Read it here, through the retype's own checks
// (executor.AdmitPartitionedRetype), before any statement runs, so a tree
// the retype would refuse stops the plan whole and the table is not left
// half-converged. The retype makes the same checks again when it runs; that
// reading is the one that decides.
//
// A plan with no online partitioned retype is admitted without a read.
// [RunDesired] calls it, and so does a desired-state dry run. A refused
// result with a nil error is the retype's refusal, classified as the run's
// partitioned-index-rebuild refusal is and naming the partitioned indexes
// the retype rebuilds; a failed result carrying the plan and no verdict,
// with its error, is a catalog read that could not finish or a tree that no
// longer matches the plan. Nothing has executed in either case and the
// detail says so. The boolean is false when the plan is not admitted.
func AdmitPlanPartitionedRetypes(ctx context.Context, pool *pgxpool.Pool, report plan.Report) (DesiredResult, bool, error) {
	for i, ps := range report.Statements {
		if ps.Execution != planner.ExecutionPartitionedRetype {
			continue
		}
		err := executor.AdmitPartitionedRetype(ctx, pool, ps.SQL)
		if err == nil {
			continue
		}
		if executor.OutcomeCode(err) == executor.CodePartitionedRetypeIndexShape {
			refused := DesiredResult{Plan: report, PartitionedIndexes: plan.RebuiltPartitionedIndexes(ps.Decisions)}
			return refused.refused(partitionedIndexRebuildRefusal(), fmt.Sprintf(
				"planned statement %d (%s) retypes a column of a partitioned table online, which cannot carry this index across: %v; nothing was executed\n"+
					"to run it, run this statement with pg-sprite migrate --alter under --force SCHEMA.TABLE, %s",
				i+1, ps.SQL, err, partitionedIndexForceNote)), false, nil
		}
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeFailed,
			Detail: fmt.Sprintf("planned statement %d of %d retypes a column of a partitioned table online, and its partitioned indexes could not be checked; nothing was executed",
				i+1, len(report.Statements)),
		}, false, fmt.Errorf("planned statement %d retypes a column of a partitioned table online: %w", i+1, err)
	}
	return DesiredResult{}, true, nil
}

package migrate

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file narrows the closed copy-and-swap gate's refusal for a retype of
// a column a partitioned parent's partitioned index reads. The planner
// routes such a change to copy-and-swap only because of the index
// (planner.Decision.RebuildsPartitionedIndexes), and the route refuses a
// partitioned parent, so naming --copy-and-swap as the way forward would
// lead the operator to a second refusal. The gate refuses it with cause
// partitioned-index-rebuild instead, and its detail names the index rebuild
// and the path that runs the change (docs/limitations.md).

// The prose behind the narrowed refusal: one line on what stopped the run,
// then the steps that run the change, each on a line of its own, for the
// door that refused it. migrate --alter refuses a partitioned index's drop
// and migrate --desired takes no --force, so each door's steps name only
// what that door, or the other one by name, accepts. Dropping the index is
// no way forward for a unique index or a constraint's index, so both say
// so and name the locked path instead.
const (
	partitionedIndexRebuildCause = "the change retypes a column a partitioned index reads: PostgreSQL relabels it in place on a plain table, " +
		"but on a partitioned parent it rebuilds every partition's attached index under ACCESS EXCLUSIVE on the whole tree, " +
		"so the change routes to copy-and-swap, which does not take a partitioned parent; --copy-and-swap does not run it, and nothing was executed"
	partitionedIndexDropNote = "PostgreSQL has no concurrent drop for a partitioned index, so the drop is a brief blocking DROP INDEX " +
		"that runs only under --accept-blocking and --allow-destructive naming the table, with --expect-fingerprint"
	partitionedIndexUniqueNote = "these steps are not for a unique index or one that backs a constraint: " +
		"while it is gone duplicates can be written, and its rebuild then fails on them, " +
		"and PostgreSQL drops a constraint's index only with its constraint"

	// partitionedIndexRebuildDetail is the imperative door's: Run and the
	// migrate --alter dry run.
	partitionedIndexRebuildDetail = partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock:\n" +
		"1. drop the partitioned index with migrate --desired, by removing it from the desired file (migrate --alter refuses the drop); " +
		partitionedIndexDropNote + "\n" +
		"2. run this statement again: with no partitioned index reading the column, it relabels in place\n" +
		"3. recreate the index with CREATE INDEX on the parent, which pg-sprite builds partition by partition\n" +
		partitionedIndexUniqueNote + "\n" +
		"or run this statement under --force SCHEMA.TABLE, which keeps the index and holds the tree-wide lock while the partition indexes rebuild"

	// partitionedIndexRebuildPlanDetail is the desired-state door's:
	// RunDesired and its dry run.
	partitionedIndexRebuildPlanDetail = partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock, in three desired-state runs:\n" +
		"1. remove the partitioned index from the desired file, keeping the column's old type, and run it; " +
		partitionedIndexDropNote + "\n" +
		"2. change the column's type in the file and run it: with no partitioned index reading the column, it relabels in place\n" +
		"3. add the index back to the file and run it, which builds it partition by partition\n" +
		partitionedIndexUniqueNote + "\n" +
		"or run the retype with migrate --alter --force SCHEMA.TABLE (migrate --desired takes no --force), " +
		"which keeps the index and holds the tree-wide lock while the partition indexes rebuild"
)

// rebuildsPartitionedIndexesOnly reports whether decisions route to
// copy-and-swap only through retypes the planner marked
// RebuildsPartitionedIndexes: at least one decision routes there, and every
// one that does is such a retype. A decision that rewrites the table for
// another reason keeps the closed route's own refusal, since dropping an
// index would not run it.
func rebuildsPartitionedIndexesOnly(decisions []planner.Decision) bool {
	routed := false
	for _, d := range decisions {
		if d.Route != planner.RouteCopyAndSwap {
			continue
		}
		if !d.RebuildsPartitionedIndexes {
			return false
		}
		routed = true
	}
	return routed
}

// closedCopySwapVerdict is the refusal for a statement [refusesClosedCopySwap]
// refuses: cause partitioned-index-rebuild when the router sends it to
// copy-and-swap only for retypes that rebuild a partitioned index, and the
// closed route's own refusal otherwise, including for a statement that
// resumes a stopped run, which only the route finishes.
func closedCopySwapVerdict(st statement.Statement, rs router.Statement, resumes bool, opts Options) verdict.Verdict {
	if !resumes && routesToClosedCopySwap(rs, opts) && rebuildsPartitionedIndexesOnly(rs.Decisions) {
		return refusedVerdict(st, partitionedIndexRebuildRefusal(), partitionedIndexRebuildDetail)
	}
	return copySwapNotEnabledVerdict(st)
}

// planRebuildsPartitionedIndexesOnly reports whether every planned
// statement the router assigned to copy-and-swap goes there only for
// retypes that rebuild a partitioned index, and at least one does.
func planRebuildsPartitionedIndexesOnly(report plan.Report) bool {
	routed := false
	for _, ps := range report.Statements {
		if ps.Backend != router.BackendCopyAndSwap {
			continue
		}
		if !rebuildsPartitionedIndexesOnly(ps.Decisions) {
			return false
		}
		routed = true
	}
	return routed
}

// closedCopySwapPlanRefusal is the whole-plan refusal [AdmitPlanCopySwapRoute]
// returns for a plan whose first copy-and-swap statement is at first: cause
// partitioned-index-rebuild when planRebuildsPartitionedIndexesOnly holds,
// and the closed route's own refusal otherwise.
func closedCopySwapPlanRefusal(report plan.Report, first int) DesiredResult {
	if planRebuildsPartitionedIndexesOnly(report) {
		return DesiredResult{Plan: report}.refused(partitionedIndexRebuildRefusal(), fmt.Sprintf(
			"planned statement %d (%s) routes to copy-and-swap: %s",
			first+1, report.Statements[first].SQL, partitionedIndexRebuildPlanDetail))
	}
	return DesiredResult{Plan: report}.refused(copySwapNotEnabledRefusal(), fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, which is not enabled for this run: %s",
		first+1, report.Statements[first].SQL, copySwapNotEnabledDetail))
}

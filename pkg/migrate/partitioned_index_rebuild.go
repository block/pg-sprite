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

// partitionedIndexRebuildDetail is the prose behind the narrowed refusal,
// shared by both front doors and their dry runs.
const partitionedIndexRebuildDetail = "the change retypes a column a partitioned index reads: PostgreSQL relabels the column in place, " +
	"but on a partitioned parent it rebuilds every partition's index attached to that partitioned index under ACCESS EXCLUSIVE on the whole partition tree, " +
	"so the change routes to copy-and-swap, which does not take a partitioned parent, and --copy-and-swap does not run it; " +
	"run it in two runs instead: first drop the partitioned index in a run of its own " +
	"(remove it from the desired file; the drop is a brief blocking DROP INDEX, since PostgreSQL has no concurrent drop for it, " +
	"which runs only under --accept-blocking and --allow-destructive naming the table, with --expect-fingerprint), " +
	"then retype the column, which relabels in place once no partitioned index reads it, and recreate the index " +
	"(CREATE INDEX on the parent, which pg-sprite builds partition by partition); " +
	"or run the statement under --force SCHEMA.TABLE, which holds the tree-wide lock while the indexes rebuild; nothing was executed"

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
			first+1, report.Statements[first].SQL, partitionedIndexRebuildDetail))
	}
	return DesiredResult{Plan: report}.refused(copySwapNotEnabledRefusal(), fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, which is not enabled for this run: %s",
		first+1, report.Statements[first].SQL, copySwapNotEnabledDetail))
}

package plan

import (
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// RouteUnfinishedPartitionedIndexDrops routes, in a desired-state report
// whose target is a partitioned table, every executable drop of an index the
// diff read as invalid to the proven drop of an unfinished partitioned index
// build's leftover: its one step becomes the statement itself with the
// execution unfinished-partitioned-index-drop. On a partitioned parent an
// invalid index is a build that did not finish, and PostgreSQL clones it onto
// every partition created later as a valid index, so a desired file that no
// longer declares it must be able to remove it; the run proves no build is
// still running before it drops it (executor.DropUnfinishedPartitionedIndex).
// The drop stays destructive: it also removes the partition indexes attached
// under the leftover. A drop the plan makes for a replaced index, and a
// statement that is not one reviewed index drop, keep their route and meet
// RoutePartitionedParent's refusal, which leaves a routed statement alone. A
// report on a table that is not partitioned must not pass through here; the
// diff never drops a plain table's invalid index.
func RouteUnfinishedPartitionedIndexDrops(report *Report) {
	for i := range report.Statements {
		st := &report.Statements[i]
		if dropsUnfinishedPartitionedIndex(*st) {
			routeToPartitionedBuild(st, planner.ExecutionUnfinishedPartitionedIndexDrop)
		}
	}
}

// dropsUnfinishedPartitionedIndex reports whether st is an executable native
// drop of one reviewed index that the diff read as invalid, with no
// replacement, that the desired table no longer declares: the shape the
// proven drop runs. A drop that makes way for a redefinition under the same
// name keeps the blocking drop, which the operator accepts.
func dropsUnfinishedPartitionedIndex(st Statement) bool {
	if st.Kind != schemadiff.ChangeDropIndex || st.Disposition != router.DispositionExecute || st.Route != planner.RouteNative {
		return false
	}
	if st.Drops == nil || st.Drops.Kind != schemadiff.DroppedIndex || !st.Drops.Invalid {
		return false
	}
	if st.Drops.Redefined {
		return false
	}
	return st.ReplacedBy == "" && st.Replacement == nil
}

package plan

import (
	"cmp"
	"slices"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
)

// This file decides which statements run as the online retype of a
// partitioned table's columns (executor.RetypePartitionedColumn) and routes
// them in a report. Both front doors ask it: migrate's run and imperative dry
// run, and diffplan's desired-state plan, so the three agree.

// RebuildsPartitionedIndexesOnly reports whether decisions route to
// copy-and-swap only through retypes the planner marked
// RebuildsPartitionedIndexes: at least one decision routes there, and every
// one that does is such a retype. A decision that rewrites the table for
// another reason keeps the closed route's own refusal, since the online
// retype would not run it.
func RebuildsPartitionedIndexesOnly(decisions []planner.Decision) bool {
	routed := false
	for _, d := range decisions {
		if d.Route != planner.RouteCopyAndSwap {
			continue
		}
		if len(d.RebuildsPartitionedIndexes) == 0 {
			return false
		}
		routed = true
	}
	return routed
}

// RebuiltPartitionedIndexes is every partitioned index the decisions'
// retypes would rebuild, once each, in name order.
func RebuiltPartitionedIndexes(decisions []planner.Decision) []preflight.PartitionedIndex {
	var indexes []preflight.PartitionedIndex
	for _, d := range decisions {
		indexes = append(indexes, d.RebuildsPartitionedIndexes...)
	}
	slices.SortFunc(indexes, func(a, b preflight.PartitionedIndex) int { return cmp.Compare(a.Name, b.Name) })
	return slices.CompactFunc(indexes, func(a, b preflight.PartitionedIndex) bool { return a.Name == b.Name })
}

// OnlineRetypeCarries reports whether the online retype carries every index
// across: each is a standalone plain or unique index. A constraint's index
// is tied to its constraint, so it cannot be replaced by a copy, and an
// index of a kind pg-sprite does not know is not assumed carriable.
func OnlineRetypeCarries(indexes []preflight.PartitionedIndex) bool {
	for _, x := range indexes {
		if x.Kind != preflight.PartitionedIndexPlain && x.Kind != preflight.PartitionedIndexUnique {
			return false
		}
	}
	return true
}

// RetypesPartitionedOnline reports whether a statement's decisions are ones
// the online partitioned retype runs: the statement goes to copy-and-swap
// only for retypes that rebuild partitioned indexes, every operation
// retypes a column, and the retype carries every such index across. Whether
// the run takes the statement also depends on the run itself, a resumed
// copy-and-swap run or a forced one being run another way, which the front
// door decides.
func RetypesPartitionedOnline(decisions []planner.Decision) bool {
	if !RebuildsPartitionedIndexesOnly(decisions) {
		return false
	}
	for _, d := range decisions {
		if d.Kind != statement.OpAlterColumnType {
			return false
		}
	}
	return OnlineRetypeCarries(RebuiltPartitionedIndexes(decisions))
}

// RoutePartitionedRetype routes, in a report on a partitioned table, every
// executing statement the router sent to copy-and-swap and whose decisions
// RetypesPartitionedOnline accepts to the online partitioned retype: the
// statement carries the native route and backend, since no shadow table is
// built, and its one step is the statement itself, with the execution
// partitioned-retype. The planner's decisions keep the copy-and-swap route
// they classified the change with, which is where PostgreSQL's own rebuild
// of the partitioned indexes sends it. The imperative dry run calls it for a
// statement migrate.RunsPartitionedRetype admits, and a desired-state plan
// for every statement, since desired-state execution takes no force and a
// stopped run's statement is marked afterwards (ResumeStoppedRun).
func RoutePartitionedRetype(report *Report) {
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute || st.Backend != router.BackendCopyAndSwap {
			continue
		}
		if !RetypesPartitionedOnline(st.Decisions) {
			continue
		}
		st.Route = planner.RouteNative
		st.Backend = router.BackendNative
		routeToPartitionedBuild(st, planner.ExecutionPartitionedRetype)
	}
}

package migrate

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file narrows the closed copy-and-swap gate's refusal for a retype of
// a column a partitioned parent's partitioned index reads. The planner
// routes such a change to copy-and-swap only because of the index
// (planner.Decision.RebuildsPartitionedIndexes), and the route refuses a
// partitioned parent, so naming --copy-and-swap as the way forward would
// lead the operator to a second refusal. migrate --alter runs a statement
// that only retypes columns online when every such index is plain or unique
// (partitioned_retype.go); the gate refuses the rest with cause
// partitioned-index-rebuild instead, names the indexes on the verdict's
// PartitionedIndexes, and its detail names each index and the path that
// runs the change (docs/limitations.md).

// The prose behind the narrowed refusal: one line on what stopped the run,
// then the way forward for the door that refused it. migrate --desired
// takes no --force, so its detail names migrate --alter for both the online
// retype and the locked run.
const (
	partitionedIndexRebuildCause = "the change retypes a column a partitioned index reads: PostgreSQL relabels it in place on a plain table, " +
		"but on a partitioned parent it rebuilds every partition's attached index under ACCESS EXCLUSIVE on the whole tree, " +
		"so the change routes to copy-and-swap, which does not take a partitioned parent; --copy-and-swap does not run it, and nothing was executed"
	partitionedIndexForceNote  = "which keeps the indexes and holds the tree-wide lock while the partition indexes rebuild"
	partitionedIndexKeepUnique = "or reach the new type by steps that keep the values' uniqueness enforced throughout"
	partitionedRetypeOnline    = "builds a copy of each partition's index while writes continue and swaps the copies in " +
		"in one brief transaction that builds no index"
)

// partitionedIndexRebuildDetail is the imperative door's: Run and the
// migrate --alter dry run. A statement whose every index the online retype
// takes is refused only because it does more than retype columns.
func partitionedIndexRebuildDetail(indexes []preflight.PartitionedIndex) string {
	if !allRetypeOnline(indexes) {
		return partitionedIndexRebuildCause + "\n" +
			refusedIndexesLine(indexes) + "\n" +
			"to run it, run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote + ", " +
			partitionedIndexKeepUnique
	}
	return partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock, run the column retypes as an ALTER TABLE of their own, which pg-sprite runs online: it " +
		partitionedRetypeOnline + "\n" +
		"or run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote
}

// partitionedRetypeOnlyDetail is the imperative door's detail for a retype
// that names its table with ONLY, which PostgreSQL refuses on a table with
// partitions, even under --force: the way forward starts with removing ONLY.
func partitionedRetypeOnlyDetail(indexes []preflight.PartitionedIndex) string {
	onlyLine := "the statement names the table with ONLY, and PostgreSQL refuses a column retype on ONLY a table with partitions, " +
		"since each partition's column must change with it"
	if !allRetypeOnline(indexes) {
		return partitionedIndexRebuildCause + "\n" +
			refusedIndexesLine(indexes) + "\n" +
			onlyLine + "\n" +
			"to run it, remove ONLY and run the statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote + ", " +
			partitionedIndexKeepUnique
	}
	return partitionedIndexRebuildCause + "\n" +
		onlyLine + "\n" +
		"to run it without the tree-wide lock, remove ONLY, and pg-sprite runs the retype online: it " + partitionedRetypeOnline
}

// partitionedIndexRebuildPlanDetail is the desired-state door's:
// RunDesired and its dry run.
func partitionedIndexRebuildPlanDetail(indexes []preflight.PartitionedIndex) string {
	force := "run the retype with migrate --alter --force SCHEMA.TABLE (migrate --desired takes no --force), " + partitionedIndexForceNote
	if !allRetypeOnline(indexes) {
		return partitionedIndexRebuildCause + "\n" +
			refusedIndexesLine(indexes) + "\n" +
			"to run it, " + force + ", " + partitionedIndexKeepUnique
	}
	return partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock, run the retype as ALTER TABLE ... ALTER COLUMN ... TYPE with migrate --alter, which " +
		partitionedRetypeOnline + ", then run the desired file again\n" +
		"or " + force
}

// refusedIndexesLine names every index with its kind and says why the
// online retype does not take them, for the kinds among them that make it
// so.
func refusedIndexesLine(indexes []preflight.PartitionedIndex) string {
	described := make([]string, 0, len(indexes))
	var constraint, unknown bool
	for _, x := range indexes {
		switch x.Kind {
		case preflight.PartitionedIndexPlain:
			described = append(described, x.Name+" (plain)")
		case preflight.PartitionedIndexUnique:
			described = append(described, x.Name+" (unique)")
		case preflight.PartitionedIndexConstraint:
			constraint = true
			described = append(described, x.Name+" (the index of constraint "+x.Constraint+")")
		default:
			unknown = true
			described = append(described, x.Name+" (of unknown kind "+string(x.Kind)+")")
		}
	}
	var why []string
	if constraint {
		why = append(why, "it replaces each partition's index with a copy, and PostgreSQL ties a constraint's index to its constraint")
	}
	if unknown {
		why = append(why, "pg-sprite cannot tell what replacing an index of unknown kind would give up")
	}
	if len(indexes) == 1 {
		return fmt.Sprintf("the partitioned index that reads the column is %s; the online retype does not take it: %s",
			described[0], strings.Join(why, ", and "))
	}
	return fmt.Sprintf("the partitioned indexes that read the column are %s; the online retype does not take them: %s",
		strings.Join(described, ", "), strings.Join(why, ", and "))
}

// rebuiltIndexes is every partitioned index the decisions' retypes would
// rebuild, once each, in name order.
func rebuiltIndexes(decisions []planner.Decision) []preflight.PartitionedIndex {
	var indexes []preflight.PartitionedIndex
	for _, d := range decisions {
		indexes = append(indexes, d.RebuildsPartitionedIndexes...)
	}
	slices.SortFunc(indexes, func(a, b preflight.PartitionedIndex) int { return cmp.Compare(a.Name, b.Name) })
	return slices.CompactFunc(indexes, func(a, b preflight.PartitionedIndex) bool { return a.Name == b.Name })
}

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
		if len(d.RebuildsPartitionedIndexes) == 0 {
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
		indexes := rebuiltIndexes(rs.Decisions)
		detail := partitionedIndexRebuildDetail(indexes)
		if ops, err := statement.ParseOps(st.SQL()); err == nil && namesTableWithOnly(ops) {
			detail = partitionedRetypeOnlyDetail(indexes)
		}
		v := refusedVerdict(st, partitionedIndexRebuildRefusal(), detail)
		v.PartitionedIndexes = indexes
		return v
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
		var decisions []planner.Decision
		for _, ps := range report.Statements {
			if ps.Backend == router.BackendCopyAndSwap {
				decisions = append(decisions, ps.Decisions...)
			}
		}
		indexes := rebuiltIndexes(decisions)
		return DesiredResult{Plan: report, PartitionedIndexes: indexes}.refused(partitionedIndexRebuildRefusal(), fmt.Sprintf(
			"planned statement %d (%s) routes to copy-and-swap: %s",
			first+1, report.Statements[first].SQL, partitionedIndexRebuildPlanDetail(indexes)))
	}
	return DesiredResult{Plan: report}.refused(copySwapNotEnabledRefusal(), fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, which is not enabled for this run: %s",
		first+1, report.Statements[first].SQL, copySwapNotEnabledDetail))
}

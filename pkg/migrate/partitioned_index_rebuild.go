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
// lead the operator to a second refusal. The gate refuses it with cause
// partitioned-index-rebuild instead, names the indexes on the verdict's
// PartitionedIndexes, and its detail names each index and the path that
// runs the change (docs/limitations.md).

// The prose behind the narrowed refusal: one line on what stopped the run,
// then the steps that run the change, each on a line of its own, for the
// door that refused it. migrate --alter refuses a partitioned index's drop
// and migrate --desired takes no --force, so each door's steps name only
// what that door, or the other one by name, accepts. Dropping the indexes
// is a way forward only when every one is plain: a unique index or a
// constraint's index leaves the locked path alone.
const (
	partitionedIndexRebuildCause = "the change retypes a column a partitioned index reads: PostgreSQL relabels it in place on a plain table, " +
		"but on a partitioned parent it rebuilds every partition's attached index under ACCESS EXCLUSIVE on the whole tree, " +
		"so the change routes to copy-and-swap, which does not take a partitioned parent; --copy-and-swap does not run it, and nothing was executed"
	partitionedIndexDropNote = "PostgreSQL has no concurrent drop for a partitioned index, so the drop is a brief blocking DROP INDEX " +
		"that runs only under --accept-blocking and --allow-destructive naming the table, with --expect-fingerprint"
	partitionedIndexForceNote  = "which keeps the indexes and holds the tree-wide lock while the partition indexes rebuild"
	partitionedIndexKeepUnique = "or reach the new type by steps that keep the values' uniqueness enforced throughout"
)

// partitionedIndexRebuildDetail is the imperative door's: Run and the
// migrate --alter dry run.
func partitionedIndexRebuildDetail(indexes []preflight.PartitionedIndex) string {
	if !allDroppable(indexes) {
		return partitionedIndexRebuildCause + "\n" +
			keptIndexesLine(indexes) + "\n" +
			"to run it, run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote + ", " +
			partitionedIndexKeepUnique
	}
	noun, pronoun := indexNoun(indexes)
	return partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock:\n" +
		"1. drop the partitioned " + noun + " " + indexNames(indexes) + " with migrate --desired, by removing " + pronoun +
		" from the desired file (migrate --alter refuses the drop); " + partitionedIndexDropNote + "\n" +
		"2. run this statement again: with no partitioned index reading the column, it relabels in place\n" +
		"3. recreate the " + noun + " with CREATE INDEX on the parent, which pg-sprite builds partition by partition\n" +
		"or run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote
}

// partitionedIndexRebuildPlanDetail is the desired-state door's:
// RunDesired and its dry run.
func partitionedIndexRebuildPlanDetail(indexes []preflight.PartitionedIndex) string {
	force := "run the retype with migrate --alter --force SCHEMA.TABLE (migrate --desired takes no --force), " + partitionedIndexForceNote
	if !allDroppable(indexes) {
		return partitionedIndexRebuildCause + "\n" +
			keptIndexesLine(indexes) + "\n" +
			"to run it, " + force + ", " + partitionedIndexKeepUnique
	}
	noun, pronoun := indexNoun(indexes)
	return partitionedIndexRebuildCause + "\n" +
		"to run it without the tree-wide lock, in three desired-state runs:\n" +
		"1. remove the partitioned " + noun + " " + indexNames(indexes) + " from the desired file, keeping the column's old type, and run it; " +
		partitionedIndexDropNote + "\n" +
		"2. change the column's type in the file and run it: with no partitioned index reading the column, it relabels in place\n" +
		"3. add the " + noun + " back to the file and run it, which builds " + pronoun + " partition by partition\n" +
		"or " + force
}

// allDroppable reports whether every index can be dropped for a while and
// recreated, so the drop path runs the change.
func allDroppable(indexes []preflight.PartitionedIndex) bool {
	for _, x := range indexes {
		if !x.Droppable() {
			return false
		}
	}
	return true
}

// indexNoun is the noun and pronoun the steps name the indexes by.
func indexNoun(indexes []preflight.PartitionedIndex) (string, string) {
	if len(indexes) == 1 {
		return "index", "it"
	}
	return "indexes", "them"
}

// indexNames lists the indexes by name, as DROP INDEX takes them.
func indexNames(indexes []preflight.PartitionedIndex) string {
	names := make([]string, 0, len(indexes))
	for _, x := range indexes {
		names = append(names, x.Name)
	}
	return strings.Join(names, ", ")
}

// keptIndexesLine names every index with its kind and says why dropping
// them is no way forward, for the kinds among them that make it so.
func keptIndexesLine(indexes []preflight.PartitionedIndex) string {
	described := make([]string, 0, len(indexes))
	var unique, constraint, unknown bool
	for _, x := range indexes {
		switch x.Kind {
		case preflight.PartitionedIndexPlain:
			described = append(described, x.Name+" (plain)")
		case preflight.PartitionedIndexUnique:
			unique = true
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
	if unique {
		why = append(why, "while a unique index is gone duplicates can be written, and its rebuild then fails on them")
	}
	if constraint {
		why = append(why, "PostgreSQL drops a constraint's index only with its constraint")
	}
	if unknown {
		why = append(why, "pg-sprite cannot tell what dropping an index of unknown kind would give up")
	}
	if len(indexes) == 1 {
		return fmt.Sprintf("the partitioned index that reads the column is %s; dropping it first is no way forward: %s",
			described[0], strings.Join(why, ", and "))
	}
	return fmt.Sprintf("the partitioned indexes that read the column are %s; dropping them first is no way forward: %s",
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
		v := refusedVerdict(st, partitionedIndexRebuildRefusal(), partitionedIndexRebuildDetail(indexes))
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

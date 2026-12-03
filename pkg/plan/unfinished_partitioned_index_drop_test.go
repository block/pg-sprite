package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// partitionedIndexDrop is a diff-derived drop of a partitioned table's index
// as the planner routes it, before the partitioned-parent policy: the
// concurrent drop a plain table's index takes.
func partitionedIndexDrop(invalid bool) plan.Statement {
	return plan.Statement{
		SQL:         "DROP INDEX s.p_ref_key",
		Kind:        schemadiff.ChangeDropIndex,
		Destructive: true,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Route: planner.RouteNative, Reason: planner.ReasonSaferIdiom, Destructive: true,
			SaferSQL:          []string{"DROP INDEX CONCURRENTLY s.p_ref_key"},
			SaferSQLExecution: planner.ExecutionAutocommit,
		}},
		ExecSQL:   []string{"DROP INDEX CONCURRENTLY s.p_ref_key"},
		Execution: planner.ExecutionAutocommit,
		Drops: &schemadiff.DroppedObject{
			Kind: schemadiff.DroppedIndex, Name: "p_ref_key",
			Definition: "CREATE UNIQUE INDEX p_ref_key ON ONLY s.p USING btree (region, ref)",
			Invalid:    invalid,
		},
	}
}

// The drop of an invalid partitioned index, an unfinished build's leftover,
// runs as the proven drop: its one step is the plain DROP INDEX with the
// unfinished-partitioned-index-drop execution, it stays executable and
// destructive, and the partitioned-parent policy that runs after leaves it
// alone rather than refusing it as a blocking drop.
func TestRouteUnfinishedPartitionedIndexDropsRoutesAnInvalidIndexDrop(t *testing.T) {
	r := plan.Report{Disposition: router.DispositionExecute, Statements: []plan.Statement{partitionedIndexDrop(true)}}

	plan.RouteUnfinishedPartitionedIndexDrops(&r)
	require.NoError(t, plan.RoutePartitionedParent(&r, 16))

	st := r.Statements[0]
	assert.Equal(t, router.DispositionExecute, st.Disposition)
	assert.Equal(t, router.BackendNative, st.Backend)
	assert.True(t, st.Destructive)
	assert.Empty(t, st.Reason)
	assert.Equal(t, []string{"DROP INDEX s.p_ref_key"}, st.ExecSQL, "the plain drop, never CONCURRENTLY")
	assert.Equal(t, planner.ExecutionUnfinishedPartitionedIndexDrop, st.Execution)
	assert.Equal(t, []string{"DROP INDEX s.p_ref_key"}, st.Decisions[0].SaferSQL)
	assert.Equal(t, planner.ExecutionUnfinishedPartitionedIndexDrop, st.Decisions[0].SaferSQLExecution)
	assert.Equal(t, router.DispositionExecute, r.Disposition)
}

// A valid partitioned index, an invalid one the plan replaces, and an
// invalid one the desired file redefines under the same name keep the
// refused blocking drop: a complete index's drop needs the blocking lock
// accepted, a replaced one's drop is checked against its replacement on the
// blocking path, and a redefinition is a change the operator accepts, not a
// rollback of a leftover.
func TestRouteUnfinishedPartitionedIndexDropsLeavesOtherDropsToTheBlockingDrop(t *testing.T) {
	valid := partitionedIndexDrop(false)
	replaced := partitionedIndexDrop(true)
	replaced.ReplacedBy = "p_ref_key_new"
	replaced.Replacement = &schemadiff.IndexReplacement{Index: "p_ref_key_new", Def: "CREATE UNIQUE INDEX p_ref_key_new ON ONLY s.p USING btree (region, ref, id)"}
	redefined := partitionedIndexDrop(true)
	redefined.Drops.Redefined = true
	for name, st := range map[string]plan.Statement{"valid": valid, "replaced": replaced, "redefined": redefined} {
		t.Run(name, func(t *testing.T) {
			r := plan.Report{Disposition: router.DispositionExecute, Statements: []plan.Statement{st}}

			plan.RouteUnfinishedPartitionedIndexDrops(&r)
			require.NoError(t, plan.RoutePartitionedParent(&r, 16))

			assert.Equal(t, router.DispositionRefuse, r.Statements[0].Disposition)
			assert.Equal(t, planner.ExecutionBlockingIndexDrop, r.Statements[0].Execution)
		})
	}
}

// The fingerprint covers the drop form: the same plain drop as the proven
// drop of a leftover and as an ordinary autocommit step are different plans,
// so a pin taken on one cannot run the other.
func TestFingerprintCoversUnfinishedPartitionedIndexDropExecution(t *testing.T) {
	r := plan.Report{Statements: []plan.Statement{partitionedIndexDrop(true)}}
	plan.RouteUnfinishedPartitionedIndexDrops(&r)
	proven := r.Statements[0]
	autocommit := proven
	autocommit.Execution = planner.ExecutionAutocommit

	assert.NotEqual(t, plan.Fingerprint([]plan.Statement{proven}), plan.Fingerprint([]plan.Statement{autocommit}))
}

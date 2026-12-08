package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Decisions as the planner would hand them over for the operations of one
// statement: a retype routed to copy-and-swap only because a partitioned
// index reads the column, a retype that rewrites the column anyway, and an
// operation that runs natively.
var (
	retypeForIndex = planner.Decision{
		Route:                      planner.RouteCopyAndSwap,
		RebuildsPartitionedIndexes: []preflight.PartitionedIndex{{Name: `"app"."orders_note_idx"`, Kind: preflight.PartitionedIndexPlain}},
	}
	retypeRewrites  = planner.Decision{Route: planner.RouteCopyAndSwap}
	nativeOperation = planner.Decision{Route: planner.RouteNative}
)

// The narrowed cause holds only when dropping the partitioned index is what
// would let the whole statement run: every operation routed to copy-and-swap
// is a marked retype. One operation that rewrites for its own reason keeps
// the closed route's cause, wherever it falls among the marked ones.
func TestRebuildsPartitionedIndexesOnly(t *testing.T) {
	tests := []struct {
		name      string
		decisions []planner.Decision
		want      bool
	}{
		{"one marked retype", []planner.Decision{retypeForIndex}, true},
		{"a marked retype beside a native operation", []planner.Decision{nativeOperation, retypeForIndex}, true},
		{"a marked retype, then one that rewrites", []planner.Decision{retypeForIndex, retypeRewrites}, false},
		{"one that rewrites, then a marked retype", []planner.Decision{retypeRewrites, retypeForIndex}, false},
		{"nothing routed to copy-and-swap", []planner.Decision{nativeOperation}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, rebuildsPartitionedIndexesOnly(tt.decisions))
		})
	}
}

// A desired-state plan gets the narrowed cause only when every statement the
// router sent to copy-and-swap goes there for a marked retype alone; a
// statement planned natively does not count either way.
func TestPlanRebuildsPartitionedIndexesOnly(t *testing.T) {
	routed := func(decisions ...planner.Decision) plan.Statement {
		return plan.Statement{Backend: router.BackendCopyAndSwap, Decisions: decisions}
	}
	native := plan.Statement{Backend: router.BackendNative, Decisions: []planner.Decision{nativeOperation}}
	tests := []struct {
		name       string
		statements []plan.Statement
		want       bool
	}{
		{"one marked statement beside a native one", []plan.Statement{native, routed(retypeForIndex)}, true},
		{"a marked statement, then an unmarked routed one", []plan.Statement{routed(retypeForIndex), routed(retypeRewrites)}, false},
		{"an unmarked routed statement, then a marked one", []plan.Statement{routed(retypeRewrites), routed(retypeForIndex)}, false},
		{"nothing routed to copy-and-swap", []plan.Statement{native}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, planRebuildsPartitionedIndexesOnly(plan.Report{Statements: tt.statements}))
		})
	}
}

// The detail renderer's own check: each door names a plain index in its
// drop step, and a set that holds a unique index or a constraint's index
// names every index with its kind and offers only the locked run, with no
// drop step, on both doors.
func TestPartitionedIndexRebuildDetailNamesEachIndex(t *testing.T) {
	plain := preflight.PartitionedIndex{Name: `"app"."orders_note_idx"`, Kind: preflight.PartitionedIndexPlain}
	unique := preflight.PartitionedIndex{Name: `"app"."orders_note_key"`, Kind: preflight.PartitionedIndexUnique}
	key := preflight.PartitionedIndex{Name: `"app"."orders_pkey"`, Kind: preflight.PartitionedIndexConstraint, Constraint: `"orders_pkey"`}

	assert.Contains(t, partitionedIndexRebuildDetail([]preflight.PartitionedIndex{plain}),
		`1. drop the partitioned index "app"."orders_note_idx" with migrate --desired`)
	assert.Contains(t, partitionedIndexRebuildPlanDetail([]preflight.PartitionedIndex{plain}),
		`1. remove the partitioned index "app"."orders_note_idx" from the desired file`)

	kept := []preflight.PartitionedIndex{plain, unique, key}
	for name, detail := range map[string]string{
		"imperative":    partitionedIndexRebuildDetail(kept),
		"desired-state": partitionedIndexRebuildPlanDetail(kept),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, detail, `"app"."orders_note_idx" (plain), "app"."orders_note_key" (unique), `+
				`"app"."orders_pkey" (the index of constraint "orders_pkey")`)
			assert.Contains(t, detail, "--force SCHEMA.TABLE")
			assert.NotContains(t, detail, "1. ", "no drop step is offered")
			assert.NotContains(t, detail, "DROP INDEX")
		})
	}

	// A kind the renderer does not know is not called plain, and gets a
	// reason of its own, so the line never ends on an empty one.
	odd := preflight.PartitionedIndex{Name: `"app"."orders_note_gist"`, Kind: "future"}
	detail := partitionedIndexRebuildDetail([]preflight.PartitionedIndex{odd})
	assert.Contains(t, detail, `"app"."orders_note_gist" (of unknown kind future); dropping it first is no way forward: `+
		"pg-sprite cannot tell what dropping an index of unknown kind would give up")
	assert.NotContains(t, detail, "(plain)")
	assert.NotContains(t, detail, "1. ", "no drop step is offered")
}

// A statement that resumes a stopped copy-and-swap run is one only the route
// finishes, so even a marked retype keeps the closed route's cause there:
// dropping an index would not finish the stopped run.
func TestClosedCopySwapVerdictKeepsTheRouteCauseForAResume(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE app.orders ALTER COLUMN note TYPE varchar(20)`)
	require.NoError(t, err)
	rs := router.Statement{
		Plan:        planner.Plan{Decisions: []planner.Decision{retypeForIndex}},
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
	}

	fresh := closedCopySwapVerdict(st, rs, false, Options{})
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, fresh.Cause)

	resumed := closedCopySwapVerdict(st, rs, true, Options{})
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, resumed.Cause)
}

package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
)

// retypeReading is the decision the planner hands over for a retype routed
// to copy-and-swap only because the partitioned index idx reads the column.
func retypeReading(idx preflight.PartitionedIndex) planner.Decision {
	return planner.Decision{
		Kind:                       statement.OpAlterColumnType,
		Route:                      planner.RouteCopyAndSwap,
		RebuildsPartitionedIndexes: []preflight.PartitionedIndex{idx},
	}
}

var (
	plainIndex      = preflight.PartitionedIndex{Name: `"app"."events_note_idx"`, Kind: preflight.PartitionedIndexPlain}
	uniqueIndex     = preflight.PartitionedIndex{Name: `"app"."events_code_key"`, Kind: preflight.PartitionedIndexUnique}
	constraintIndex = preflight.PartitionedIndex{Name: `"app"."events_pkey"`, Kind: preflight.PartitionedIndexConstraint, Constraint: `"events_pkey"`}
)

// The narrowed cause holds only when the partitioned indexes are what send
// the whole statement to copy-and-swap: every operation routed there is a
// marked retype. One operation that rewrites for its own reason keeps the
// closed route's cause, wherever it falls among the marked ones.
func TestRebuildsPartitionedIndexesOnly(t *testing.T) {
	marked := retypeReading(plainIndex)
	rewrites := planner.Decision{Route: planner.RouteCopyAndSwap}
	native := planner.Decision{Route: planner.RouteNative}
	tests := []struct {
		name      string
		decisions []planner.Decision
		want      bool
	}{
		{"one marked retype", []planner.Decision{marked}, true},
		{"a marked retype beside a native operation", []planner.Decision{native, marked}, true},
		{"a marked retype, then one that rewrites", []planner.Decision{marked, rewrites}, false},
		{"one that rewrites, then a marked retype", []planner.Decision{rewrites, marked}, false},
		{"nothing routed to copy-and-swap", []planner.Decision{native}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, plan.RebuildsPartitionedIndexesOnly(tt.decisions))
		})
	}
}

// The online retype takes a statement of column retypes whose rebuilt
// indexes are plain or unique. A constraint's index, or an operation that is
// not a retype, even one that runs natively, keeps the statement off it.
func TestRetypesPartitionedOnline(t *testing.T) {
	native := planner.Decision{Kind: statement.OpAddColumn, Route: planner.RouteNative}
	tests := []struct {
		name      string
		decisions []planner.Decision
		want      bool
	}{
		{"a retype a plain index reads", []planner.Decision{retypeReading(plainIndex)}, true},
		{"retypes a plain and a unique index read", []planner.Decision{retypeReading(plainIndex), retypeReading(uniqueIndex)}, true},
		{"a retype a constraint's index reads", []planner.Decision{retypeReading(constraintIndex)}, false},
		{"a retype beside an added column", []planner.Decision{retypeReading(plainIndex), native}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, plan.RetypesPartitionedOnline(tt.decisions))
		})
	}
}

// RoutePartitionedRetype moves an executing copy-and-swap statement the
// online retype takes to the native route and backend, with the statement
// as its one step and the partitioned-retype execution, and keeps the
// decisions' copy-and-swap route. It leaves alone a statement whose index
// backs a constraint, a refused one, and a native one.
func TestRoutePartitionedRetypeRoutesOnlyWhatTheRetypeTakes(t *testing.T) {
	const retype = `ALTER TABLE app.events ALTER COLUMN note TYPE varchar(20)`
	routed := func(idx preflight.PartitionedIndex) plan.Statement {
		return plan.Statement{
			SQL:         retype,
			Route:       planner.RouteCopyAndSwap,
			Backend:     router.BackendCopyAndSwap,
			Disposition: router.DispositionExecute,
			Decisions:   []planner.Decision{retypeReading(idx)},
		}
	}

	r := plan.Report{Disposition: router.DispositionExecute, Statements: []plan.Statement{routed(plainIndex)}}
	plan.RoutePartitionedRetype(&r)
	st := r.Statements[0]
	assert.Equal(t, planner.RouteNative, st.Route)
	assert.Equal(t, router.BackendNative, st.Backend)
	assert.Equal(t, planner.ExecutionPartitionedRetype, st.Execution)
	assert.Equal(t, []string{retype}, st.ExecSQL)
	assert.Equal(t, planner.RouteCopyAndSwap, st.Decisions[0].Route, "the decision keeps the route the planner classified")

	r = plan.Report{Disposition: router.DispositionExecute, Statements: []plan.Statement{routed(constraintIndex)}}
	plan.RoutePartitionedRetype(&r)
	assert.Equal(t, router.BackendCopyAndSwap, r.Statements[0].Backend, "a constraint's index keeps the statement on copy-and-swap")
	assert.Empty(t, r.Statements[0].Execution)

	refused := routed(plainIndex)
	refused.Disposition = router.DispositionRefuse
	r = plan.Report{Disposition: router.DispositionRefuse, Statements: []plan.Statement{refused}}
	plan.RoutePartitionedRetype(&r)
	assert.Equal(t, router.BackendCopyAndSwap, r.Statements[0].Backend, "a refused statement is left alone")
	assert.Empty(t, r.Statements[0].Execution)

	native := plan.Statement{SQL: retype, ExecSQL: []string{retype}, Execution: planner.ExecutionAutocommit,
		Route: planner.RouteNative, Backend: router.BackendNative, Disposition: router.DispositionExecute}
	r = plan.Report{Disposition: router.DispositionExecute, Statements: []plan.Statement{native}}
	plan.RoutePartitionedRetype(&r)
	assert.Equal(t, planner.ExecutionAutocommit, r.Statements[0].Execution, "a native statement is left alone")
}

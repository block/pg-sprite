package migrate

import (
	"fmt"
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

// The detail renderer's own check. When the online retype takes every
// index, each door points at it: the imperative one at running the retypes
// as an ALTER TABLE of their own, the desired-state one at migrate --alter.
// A set that holds a constraint's index names every index with its kind,
// says why the online retype does not take it, and offers only the locked
// run, on both doors.
func TestPartitionedIndexRebuildDetailNamesEachIndex(t *testing.T) {
	plain := preflight.PartitionedIndex{Name: `"app"."orders_note_idx"`, Kind: preflight.PartitionedIndexPlain}
	unique := preflight.PartitionedIndex{Name: `"app"."orders_note_key"`, Kind: preflight.PartitionedIndexUnique}
	key := preflight.PartitionedIndex{Name: `"app"."orders_pkey"`, Kind: preflight.PartitionedIndexConstraint, Constraint: `"orders_pkey"`}

	online := []preflight.PartitionedIndex{plain, unique}
	assert.Contains(t, partitionedIndexRebuildDetail(online), "run the column retypes as an ALTER TABLE of their own, which pg-sprite runs online")
	assert.Contains(t, partitionedIndexRebuildPlanDetail(online), "run the retype as ALTER TABLE ... ALTER COLUMN ... TYPE with migrate --alter, which builds a copy")

	kept := []preflight.PartitionedIndex{plain, unique, key}
	for name, detail := range map[string]string{
		"imperative":    partitionedIndexRebuildDetail(kept),
		"desired-state": partitionedIndexRebuildPlanDetail(kept),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, detail, `"app"."orders_note_idx" (plain), "app"."orders_note_key" (unique), `+
				`"app"."orders_pkey" (the index of constraint "orders_pkey"); the online retype does not take them: `+
				"it replaces each partition's index with a copy, and PostgreSQL ties a constraint's index to its constraint")
			assert.Contains(t, detail, "--force SCHEMA.TABLE")
			assert.NotContains(t, detail, "builds a copy of each partition's index", "the online retype is not offered")
		})
	}

	// A kind the renderer does not know is not called plain, and gets a
	// reason of its own, so the line never ends on an empty one.
	odd := preflight.PartitionedIndex{Name: `"app"."orders_note_gist"`, Kind: "future"}
	detail := partitionedIndexRebuildDetail([]preflight.PartitionedIndex{odd})
	assert.Contains(t, detail, `"app"."orders_note_gist" (of unknown kind future); the online retype does not take it: `+
		"pg-sprite cannot tell what replacing an index of unknown kind would give up")
	assert.NotContains(t, detail, "(plain)")
	assert.NotContains(t, detail, "builds a copy of each partition's index", "the online retype is not offered")
}

// The online retype runs a statement only when dropping the partitioned
// indexes is what keeps it off copy-and-swap, every operation retypes a
// column, every index is plain or unique, and neither a resume nor --force
// takes it elsewhere. Whether copy-and-swap is opened does not matter: the
// route refuses a partitioned parent either way.
func TestRunsPartitionedRetype(t *testing.T) {
	routedSQL := func(sql string, decisions ...planner.Decision) router.Statement {
		return router.Statement{
			Plan:        planner.Plan{Statement: sql, Decisions: decisions},
			Backend:     router.BackendCopyAndSwap,
			Disposition: router.DispositionExecute,
		}
	}
	routed := func(decisions ...planner.Decision) router.Statement {
		return routedSQL(`ALTER TABLE app.orders ALTER COLUMN note TYPE varchar(20)`, decisions...)
	}
	retypeOf := func(kinds ...preflight.PartitionedIndexKind) planner.Decision {
		d := planner.Decision{Kind: statement.OpAlterColumnType, Route: planner.RouteCopyAndSwap}
		for i, k := range kinds {
			d.RebuildsPartitionedIndexes = append(d.RebuildsPartitionedIndexes,
				preflight.PartitionedIndex{Name: fmt.Sprintf(`"app"."orders_note_%d"`, i), Kind: k})
		}
		return d
	}
	relabel := planner.Decision{Kind: statement.OpAlterColumnType, Route: planner.RouteNative}
	addColumn := planner.Decision{Kind: statement.OpAddColumn, Route: planner.RouteNative}
	opened := Options{CopySwap: CopySwapOptions{Enabled: true}}
	tests := []struct {
		name    string
		rs      router.Statement
		resumes bool
		opts    Options
		want    bool
	}{
		{"a retype over a plain index", routed(retypeOf(preflight.PartitionedIndexPlain)), false, Options{}, true},
		{"a retype over a unique index", routed(retypeOf(preflight.PartitionedIndexUnique)), false, Options{}, true},
		{"beside a relabel of a column no index reads", routed(relabel, retypeOf(preflight.PartitionedIndexPlain)), false, Options{}, true},
		{"with copy-and-swap opened", routed(retypeOf(preflight.PartitionedIndexPlain)), false, opened, true},
		{"a constraint's index among them", routed(retypeOf(preflight.PartitionedIndexPlain, preflight.PartitionedIndexConstraint)), false, Options{}, false},
		{"an index of unknown kind", routed(retypeOf("future")), false, Options{}, false},
		{"beside an added column", routed(addColumn, retypeOf(preflight.PartitionedIndexPlain)), false, Options{}, false},
		{"a retype that rewrites anyway", routed(retypeOf(preflight.PartitionedIndexPlain), retypeRewrites), false, Options{}, false},
		{"resuming a stopped run", routed(retypeOf(preflight.PartitionedIndexPlain)), true, Options{}, false},
		{"under --force", routed(retypeOf(preflight.PartitionedIndexPlain)), false, Options{Force: "app.orders"}, false},
		// PostgreSQL refuses a column retype on ONLY a table with
		// partitions, so the route never takes one.
		{"naming the table with ONLY", routedSQL(`ALTER TABLE ONLY app.orders ALTER COLUMN note TYPE varchar(20)`,
			retypeOf(preflight.PartitionedIndexPlain)), false, Options{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runsPartitionedRetype(tt.rs, tt.resumes, tt.opts))
		})
	}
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

// A retype that names its table with ONLY keeps the partitioned-index-rebuild
// refusal it had before the online retype existed, and its way forward
// starts with removing ONLY, since PostgreSQL refuses the ONLY form on a
// table with partitions, under --force too.
func TestClosedCopySwapVerdictTellsAnOnlyRetypeToRemoveOnly(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE ONLY app.orders ALTER COLUMN note TYPE varchar(20)`)
	require.NoError(t, err)
	rs := router.Statement{
		Plan:        planner.Plan{Statement: st.SQL(), Decisions: []planner.Decision{retypeForIndex}},
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
	}
	require.False(t, runsPartitionedRetype(rs, false, Options{}), "the online retype does not take ONLY")

	v := closedCopySwapVerdict(st, rs, false, Options{})
	assert.Equal(t, verdict.CausePartitionedIndexRebuild, v.Cause)
	assert.Contains(t, v.Detail, "remove ONLY, and pg-sprite runs the retype online")
	assert.NotContains(t, v.Detail, "run the column retypes as an ALTER TABLE of their own")
}

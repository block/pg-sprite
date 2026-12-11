// Package router assigns every classified statement to an execution
// backend. It sits between the planner (which decides what must change and
// how PostgreSQL would treat it) and the executors (which decide how a
// change actually runs), and is the single place migration policy lives:
// which backends exist, which are available, and what happens to a
// statement whose backend is not built yet. Callers branch on the typed
// Backend and Disposition, never on prose.
//
// This is a periphery package (see SAFETY.md): a routed plan is a request.
// Executors enforce their own protections regardless of the route.
package router

import (
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
)

// Backend identifies an execution strategy.
type Backend string

// The backends the router can assign. A refused statement has no backend.
const (
	// BackendNative runs the change as direct PostgreSQL DDL (the safer
	// online idiom when the planner constructed one) under bounded
	// lock_timeout / statement_timeout.
	BackendNative Backend = "native"
	// BackendCopyAndSwap performs the change as a shadow-table copy with a
	// logical-replication catch-up and a locked cutover swap.
	BackendCopyAndSwap Backend = "copy-and-swap"
)

// Backends returns the closed set of Backend values. It is part of the
// plan-report contract (docs/plan-report.md): the set changes only with a
// format_version bump, and a consumer that meets an unrecognized value must
// treat the statement as unknown and refuse it.
func Backends() []Backend {
	return []Backend{BackendNative, BackendCopyAndSwap}
}

// available reports whether the assigned backend can run the classified
// statement in this build. This is the routing policy for backends: the
// native backend runs every statement the planner routes to it; the
// copy-and-swap backend runs a statement only when every operation the
// planner sent its way is a change the shadow-table engine carries. A
// reason the engine does not carry yet marks the statement unavailable
// rather than pretending it could run.
func available(b Backend, p planner.Plan) bool {
	switch b {
	case BackendNative:
		return true
	case BackendCopyAndSwap:
		return copyAndSwapCarries(p)
	default:
		return false
	}
}

// copyAndSwapCarries reports whether the copy-and-swap engine carries every
// copy-and-swap-routed operation in the plan. Operations the planner routes
// natively ride along: they run inside the same gated ALTER on the shadow.
func copyAndSwapCarries(p planner.Plan) bool {
	for _, d := range p.Decisions {
		if d.Route != planner.RouteCopyAndSwap {
			continue
		}
		if !copyAndSwapCarriesOperation(d) {
			return false
		}
	}
	return true
}

// copyAndSwapCarriesOperation names the one copy-and-swap decision the
// engine carries: a type rewrite of an existing column (ALTER COLUMN TYPE).
// The shadow is built by running the gated ALTER on an empty LIKE clone and
// the copy converts each row through the statement's own conversion, which
// is exactly what retyping a column needs. The other copy-and-swap decisions
// still name real rewrites PostgreSQL would do under ACCESS EXCLUSIVE, but
// the engine has no carrying path for them yet: a volatile default would be
// evaluated chunk by chunk as the copy runs rather than once for the table,
// a stored generated column's recompute has no checksum that proves it, a
// relocation is undone by the fidelity step that carries the source's
// tablespace to the shadow, and an added column whose type rewrites (a
// domain with a CHECK or NOT NULL) is a column the source lacks, which the
// chunk copy and the stream would each have to fill from its default with
// nothing yet proving the two agree.
func copyAndSwapCarriesOperation(d planner.Decision) bool {
	return d.Kind == statement.OpAlterColumnType && d.Reason == planner.ReasonTypeRewrite
}

// Disposition is what would happen to one statement if the routed plan were
// executed now.
type Disposition string

// The dispositions a routed statement can carry.
const (
	// DispositionExecute: the assigned backend is available; the statement
	// would run.
	DispositionExecute Disposition = "execute"
	// DispositionRewriteRequired: the planner says the submitted form
	// blocks and must run as a safer idiom, but no executable rewrite was
	// constructed (a multi-operation statement, or a pattern the planner
	// cannot build). The statement will be refused at execution rather
	// than run in its blocking form.
	DispositionRewriteRequired Disposition = "rewrite-required"
	// DispositionUnavailable: the change needs a carrying path its backend
	// does not implement in this build; the statement would be refused at
	// execution.
	DispositionUnavailable Disposition = "unavailable"
	// DispositionRefuse: the planner refused the statement; no backend is
	// assigned.
	DispositionRefuse Disposition = "refuse"
)

// Dispositions returns the closed set of Disposition values, in severity
// order. It is part of the plan-report contract (docs/plan-report.md): the
// set changes only with a format_version bump, and a consumer that meets an
// unrecognized value must treat the statement as unknown and refuse it.
func Dispositions() []Disposition {
	return []Disposition{
		DispositionExecute,
		DispositionRewriteRequired,
		DispositionUnavailable,
		DispositionRefuse,
	}
}

// worse orders dispositions for aggregation:
// refuse > unavailable > rewrite-required > execute.
func worse(a, b Disposition) Disposition {
	rank := map[Disposition]int{
		DispositionExecute:         0,
		DispositionRewriteRequired: 1,
		DispositionUnavailable:     2,
		DispositionRefuse:          3,
	}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Statement is one routed statement: the planner's classification plus the
// backend assignment and the literal SQL the native backend would execute.
type Statement struct {
	planner.Plan
	// Backend is the assigned execution strategy; empty for refusals.
	Backend Backend `json:"backend,omitempty"`
	// Disposition is what execution would do with the statement now.
	Disposition Disposition `json:"disposition"`
	// ExecSQL is the ordered SQL the native backend would run: the
	// planner's safer sequence when it constructed one, otherwise the
	// submitted statement. Execution contract: the steps run one at a
	// time, in order, each in its own implicit transaction — never wrapped
	// in an enclosing transaction block, which the CONCURRENTLY forms
	// refuse. Empty for non-native routes and for statements the engine
	// will not run (DispositionRewriteRequired).
	ExecSQL []string `json:"exec_sql,omitempty"`
}

// Plan is the routed plan for an ordered statement list: one routed
// statement per input plan plus the aggregate disposition (the worst of its
// statements — one unavailable backend makes the whole plan unavailable,
// one refusal refuses it).
type Plan struct {
	// Statements are the routed statements, in input order.
	Statements []Statement `json:"statements"`
	// Disposition is the aggregate disposition.
	Disposition Disposition `json:"disposition"`
}

// Route assigns a backend to every classified statement. It is pure policy:
// no parsing, no database access — classification happens before, execution
// after.
func Route(plans []planner.Plan) Plan {
	routed := Plan{Statements: make([]Statement, 0, len(plans)), Disposition: DispositionExecute}
	for _, p := range plans {
		st := routeStatement(p)
		routed.Disposition = worse(routed.Disposition, st.Disposition)
		routed.Statements = append(routed.Statements, st)
	}
	return routed
}

// routeStatement maps one classified statement to its backend and
// disposition.
func routeStatement(p planner.Plan) Statement {
	st := Statement{Plan: p}
	switch p.Route {
	case planner.RouteNative:
		st.Backend = BackendNative
	case planner.RouteCopyAndSwap:
		st.Backend = BackendCopyAndSwap
	case planner.RouteRefuse:
		st.Disposition = DispositionRefuse
		return st
	default:
		// An unknown route is a planner/router version skew; refuse it
		// rather than guess a backend.
		st.Disposition = DispositionRefuse
		return st
	}
	if !available(st.Backend, p) {
		st.Disposition = DispositionUnavailable
		return st
	}
	if st.Backend == BackendNative {
		sql, ok := nativeExecSQL(p)
		if !ok {
			st.Disposition = DispositionRewriteRequired
			return st
		}
		st.ExecSQL = sql
	}
	st.Disposition = DispositionExecute
	return st
}

// nativeExecSQL is the literal SQL the native backend would run for a
// native-routed statement: the planner's safer sequence when it constructed
// one, otherwise the submitted form — but only when every decision is safe
// to run as submitted. A safer-idiom decision without a constructed rewrite
// yields no executable SQL: running the submitted form would falsify the
// plan's own reason.
//
// A safer sequence stands for the whole statement. The planner keeps one
// only for a single-operation statement, and for one multi-operation shape,
// a CHECK replaced under its own name, where it rides on the ADD's decision
// and the drop beside it is safe to run as submitted; Classify drops a
// sequence from any other operation of a multi-operation statement. A
// multi-operation statement is executed through a sequence only when
// exactly one decision carries it and every other decision is safe to run
// as submitted.
func nativeExecSQL(p planner.Plan) ([]string, bool) {
	var safer []string
	for _, d := range p.Decisions {
		switch {
		case len(d.SaferSQL) > 0 && safer != nil:
			return nil, false
		case len(d.SaferSQL) > 0:
			safer = d.SaferSQL
		case !d.ExecutableAsSubmitted():
			return nil, false
		}
	}
	if safer != nil {
		return safer, true
	}
	return []string{p.Statement}, true
}

package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// admitCopySwap is the second half of desired-state admission, for a plan
// the router sends in part through the copy-and-swap backend. The router
// decides the route from the statement alone; whether the route can run is
// a fact about the table and the server — a primary key, no foreign keys or
// triggers or dependent views, logical decoding (desired-state execution
// takes no block-writes acknowledgement, so the route is always live), disk
// for the shadow — that only the route's preflight reads. Read it
// here, before any statement runs, so a plan the preflight would refuse is
// refused whole and the native statements planned ahead of the retype do
// not commit first and leave the table half-converged.
//
// A plan with no copy-and-swap statement is admitted without a read. A
// routed plan whose policy keeps the route closed (CopySwapOptions.Enabled
// unset) is refused whole before the preflight reads anything, with the
// same reason and cause the imperative door gives; planning has already
// read the catalog to produce the plan. The preflight is run
// once: every statement in a plan is on the one table the plan converges.
// The route runs the same preflight again at execution, in the session that
// executes, and that reading is the one that decides; this one keeps
// admission all-or-nothing.
//
// Two shapes, as RunDesired's: a refusal is the refused result with a nil
// error; a stop — the route's connection not wired, which is
// ErrCopySwapConnectionRequired, wired to another database than the pool,
// which is a CopySwapConnectionMismatchError, a pool whose sessions cannot
// read when they started, which wraps dbconn.ErrSessionStartHidden, a pool smaller than
// CopySwapMinConns, which wraps executor.ErrPoolTooSmall, a preflight
// that could not finish, or a shape refusal, or the environment preview
// beside it, that lists a cause outside the closed set, which wraps
// executor.ErrInvariantViolation — is a failed
// result carrying the plan and no verdict, with its error. Nothing has
// executed in either case and the detail says so.
func admitCopySwap(ctx context.Context, pool *pgxpool.Pool, report plan.Report, opts Options) (DesiredResult, bool, error) {
	first, routed := firstCopySwapStatement(report)
	if !routed {
		return DesiredResult{}, true, nil
	}
	if refusal, admitted := AdmitPlanCopySwapRoute(report, opts); !admitted {
		return refusal, false, nil
	}
	stopped := func(what string, err error) (DesiredResult, bool, error) {
		return stoppedCopySwapPlan(report, first, what, err)
	}
	if opts.CopySwap.Connection.URL == "" {
		return stopped("the route's connection is not configured", ErrCopySwapConnectionRequired)
	}
	if err := checkCopySwapConnection(ctx, pool, opts.CopySwap.Connection); err != nil {
		if _, ok := errors.AsType[*CopySwapConnectionMismatchError](err); ok {
			return stopped("the route's connection reaches another database than the pool", err)
		}
		if errors.Is(err, dbconn.ErrSessionStartHidden) {
			return stopped("the pool's sessions cannot read when they started", err)
		}
		return stopped("the route's connection could not be checked against the pool", err)
	}
	if err := schemachange.CheckPool(pool, opts.CopySwap.Copier); err != nil {
		return stopped("the pool is too small for the route", err)
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return stopped("the route's checkpoint store could not be opened", err)
	}
	refusal, refused, what, err := preflightCopySwapPlan(ctx, pool, store, store, report, first, opts)
	if err != nil {
		return stopped(what, err)
	}
	if refused {
		return refusal, false, nil
	}
	return DesiredResult{}, true, nil
}

// AdmitPlanCopySwapPreflight is a desired-state dry run's reading of the
// copy-and-swap admission [RunDesired] makes before any planned statement
// runs, for a plan the router sends in part through copy-and-swap: the
// closed route's refusal, as [AdmitPlanCopySwapRoute] gives it, and then
// the route's preflight — privileges, the table's shape, logical decoding,
// and disk headroom against opts.CopySwap.FreeDiskBytes beside the slot lag
// ceiling — run once against the live table under opts, as the run's
// admission runs it, and then the run's refusal of a done row whose
// retained source still stands, read from the table's checkpoint row (see
// [schemachange.ForecastRowRefusal]). A refusal is the whole-plan result
// the run ends in, every shape cause listed. The preflight writes nothing
// (ST-6). For a table a copy-and-swap run is stopped on, it reads the size
// of the leftover shadow table, which takes ACCESS SHARE on it and so
// waits, up to the pool's lock_timeout, for a session altering that shadow.
//
// read is the dry run's [StoppedRun] of the plan's table, the read
// [AdmitPlanStoppedRun] and [ResumesStoppedRun] answer from: the disk
// headroom of a resume is measured for the row that read records, so the
// row that finishes or is discarded after that read is still the one
// measured. The shadow and slot that row names are read from the catalog
// when the preflight runs, so once a finish or a discard has removed them,
// nothing is discounted and the preflight asks a fresh run's disk. The
// done-row forecast reads the row again, since it needs a terminal row
// the read does not keep. For a plan that routes a statement to
// copy-and-swap, a read for another table, or the zero StoppedRun, is
// refused as an invariant violation, with the failed result; a plan with
// no such statement, or one the closed route refuses, never looks at it.
//
// It claims what the run's admission decides and no more. Every planned
// statement is on the one table the plan converges, so the run reads the
// preflight again when it reaches each copy-and-swap statement, against
// the table the statements planned before it leave; for any statement but
// the plan's first, that reading may differ from this one, and only the
// run can make it. Whether opts.CopySwap.Connection reaches the pool's
// database, whether the pool's sessions can read when they started, and
// whether the pool is large enough are the run's too, as for
// [AdmitCopySwapPreflight]. A plan with no copy-and-swap statement is
// admitted without a read. The boolean is false when it refuses, as for
// [AdmitPlan]; a non-nil error is a preflight that could not finish, or a
// shape refusal, or the environment preview beside it, with a cause outside
// the closed set, which wraps
// executor.ErrInvariantViolation, and nothing has been decided. It comes
// with the failed result carrying the plan that the run ends in for the
// same error, so a caller can show it as the run would.
func AdmitPlanCopySwapPreflight(ctx context.Context, pool *pgxpool.Pool, report plan.Report, read StoppedRun, opts Options) (DesiredResult, bool, error) {
	first, routed := firstCopySwapStatement(report)
	if !routed {
		return DesiredResult{}, true, nil
	}
	if refusal, admitted := AdmitPlanCopySwapRoute(report, opts); !admitted {
		return refusal, false, nil
	}
	rows, err := read.CheckpointReader(report.Schema, report.Table)
	if err != nil {
		return stoppedCopySwapPlan(report, first, "the stopped-run read it was handed is not the read of the plan's table", err)
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return stoppedCopySwapPlan(report, first, "the route's checkpoint store could not be opened", err)
	}
	refusal, refused, what, err := preflightCopySwapPlan(ctx, pool, store, rows, report, first, opts)
	if err != nil {
		return stoppedCopySwapPlan(report, first, what, err)
	}
	return refusal, !refused, nil
}

// stoppedCopySwapPlan is the result a desired-state run ends in when its
// copy-and-swap admission cannot decide: failed, carrying the plan, with a
// detail that says nothing was executed, beside the error that says why.
func stoppedCopySwapPlan(report plan.Report, first int, what string, err error) (DesiredResult, bool, error) {
	return DesiredResult{
		Plan:    report,
		Outcome: verdict.OutcomeFailed,
		Detail: fmt.Sprintf("planned statement %d of %d routes to copy-and-swap and %s; nothing was executed",
			first+1, len(report.Statements), what),
	}, false, fmt.Errorf("planned statement %d routes to copy-and-swap: %w", first+1, err)
}

// preflightCopySwapPlan runs the route's preflight for the plan's table
// under opts.CopySwap and, when it refuses, returns the whole-plan refusal
// naming planned statement first, with refused set. rows is what the
// resume's disk measure reads the stopped run's row from: the store for
// the run, the dry run's one read for the dry run. store is read for the
// done-row forecast. A non-nil error is a preflight that could not decide,
// and what says why in the words a stopped run's detail takes.
func preflightCopySwapPlan(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, rows schemachange.CheckpointReader,
	report plan.Report, first int, opts Options) (refusal DesiredResult, refused bool, what string, err error) {
	_, preflightErr := checkCopySwap(ctx, pool, rows, report.Schema, report.Table, opts.CopySwap)
	if preflightErr == nil {
		return forecastCopySwapPlanRow(ctx, pool, store, report, first, opts)
	}
	noLogicalDecoding := preflight.CopySwapRefusalCauseOf(preflightErr) == preflight.CopySwapCauseLogicalDecodingUnavailable
	r, detail, err := classifyCopySwapPreflight(preflightErr)
	if err != nil {
		return DesiredResult{}, false, "the route's preflight could not finish", err
	}
	if noLogicalDecoding {
		// Desired-state execution takes no block-writes acknowledgement,
		// so the offline route is the imperative door, one statement at a
		// time.
		detail += fmt.Sprintf("; to run offline instead, blocking the table's writes until each swap, run each planned statement with migrate --alter --block-writes %s.%s",
			report.Schema, report.Table)
	}
	refusal, err = refuseCopySwapPlan(report, first, preflightErr, r, detail)
	if err != nil {
		return DesiredResult{}, false, "the route's preflight refused the table with a cause outside the closed set", err
	}
	refusal, err = previewCopySwapRunPlan(ctx, pool, refusal, report, first, detail, opts.CopySwap.environment().LogicalDecoding)
	if err != nil {
		return DesiredResult{}, false, "the environment preview beside its shape refusal listed a fact outside the closed set", err
	}
	return refusal, true, "", nil
}

// forecastCopySwapPlanRow is the plan's reading of the refusals the run
// makes from the table's checkpoint row under its lock (see
// [schemachange.ForecastRowRefusal]), asked once the route's preflight
// passes. A done row whose retained source still stands refuses every
// copy-and-swap statement on the table, so the plan is refused whole
// before any planned statement runs, by the run as by its dry run, rather
// than after the native statements ahead of it committed. A read that
// fails is an error, with what saying why; nothing is refused.
func forecastCopySwapPlanRow(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, report plan.Report, first int, opts Options) (DesiredResult, bool, string, error) {
	rowErr := schemachange.ForecastRowRefusal(ctx, pool, store, report.Schema, report.Table, opts.CopySwap.runOptions(opts.logger()))
	cause := schemachange.RefusalCauseOf(rowErr)
	if cause == "" {
		if rowErr != nil {
			return DesiredResult{}, false, "the table's checkpoint row could not be read", rowErr
		}
		return DesiredResult{}, false, "", nil
	}
	r, ok := shadowRefusal(cause)
	if !ok {
		return DesiredResult{}, false, "the table's checkpoint row was refused with a cause outside the closed set",
			fmt.Errorf("%w: checkpoint row refusal carries unclassified cause %q", executor.ErrInvariantViolation, cause)
	}
	detail := rowErr.Error()
	if retained, ok := errors.AsType[*schemachange.RetainedSourceError](rowErr); ok {
		detail = retainedSourceRefusalDetail(retained)
	}
	refusal, err := refuseCopySwapPlan(report, first, rowErr, r, detail)
	if err != nil {
		return DesiredResult{}, false, "the table's checkpoint row was refused with a cause outside the closed set", err
	}
	return refusal, true, "", nil
}

// AdmitPlanCopySwapRoute is the gate desired-state admission asks first of
// a plan the router sends in part through copy-and-swap: while opts keep
// the route closed (CopySwapOptions.Enabled unset), the plan is refused
// whole, native statements included, with reason copy-and-swap-refused and
// cause copy-and-swap-not-enabled, naming the first routed statement,
// before anything is read or runs. A plan that routes there only retypes
// of columns a partitioned parent's partitioned index reads is refused
// with cause partitioned-index-rebuild instead, since opening the route
// would not run it. [RunDesired] asks it before the route's
// preflight; a desired-state dry run asks it with the options the run would
// take, so its preview cannot report as executable a plan that routes a
// statement to copy-and-swap and that the run refuses for it. It keys on
// the routing alone and reads no stopped run. Of opts it reads only
// CopySwap.Enabled, so a host that decides the route at plan time may pass
// Options{CopySwap: CopySwapOptions{Enabled: enabled}} and nothing else.
// A plan with no copy-and-swap statement is admitted. The boolean is false
// when it refuses, as for [AdmitPlan].
func AdmitPlanCopySwapRoute(report plan.Report, opts Options) (DesiredResult, bool) {
	first, routed := firstCopySwapStatement(report)
	if !routed {
		return DesiredResult{}, true
	}
	if opts.CopySwap.Enabled {
		return DesiredResult{}, true
	}
	return closedCopySwapPlanRefusal(report, first), false
}

// refuseCopySwapPlan is the whole-plan refusal for a table the route's
// preflight refused, naming the first planned statement that routes to it.
// A refusal for the table's shape lists every shape cause, as the
// imperative verdict does; a cause outside the closed set is an invariant
// violation, and nothing is refused. [refuseCopySwapRunPlan] adds the
// environment preview.
func refuseCopySwapPlan(report plan.Report, first int, preflightErr error, r verdict.Refusal, detail string) (DesiredResult, error) {
	result := DesiredResult{Plan: report}.refused(r, copySwapPlanRefusalDetail(report, first, detail))
	shape, ok := errors.AsType[*preflight.UnsupportedCopySwapShapeError](preflightErr)
	if !ok {
		return result, nil
	}
	causes, err := copySwapShapeCauses(shape.Causes)
	if err != nil {
		return DesiredResult{}, err
	}
	result.Causes = causes
	return result, nil
}

// copySwapPlanRefusalDetail is the detail of a whole-plan refusal for a
// table the route's preflight refused: the first routed statement, then
// the preflight's own detail.
func copySwapPlanRefusalDetail(report plan.Report, first int, detail string) string {
	return fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, whose preflight refused the table: %s; nothing was executed",
		first+1, report.Statements[first].SQL, detail)
}

// firstCopySwapStatement returns the position of the first planned
// statement the router assigned to the copy-and-swap backend, and whether
// there is one.
func firstCopySwapStatement(report plan.Report) (int, bool) {
	for i, ps := range report.Statements {
		if ps.Backend == router.BackendCopyAndSwap {
			return i, true
		}
	}
	return 0, false
}

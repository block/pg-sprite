package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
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
// that could not finish, or a shape refusal that lists a cause outside the
// closed set, which wraps executor.ErrInvariantViolation — is a failed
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
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeFailed,
			Detail: fmt.Sprintf("planned statement %d of %d routes to copy-and-swap and %s; nothing was executed",
				first+1, len(report.Statements), what),
		}, false, fmt.Errorf("planned statement %d routes to copy-and-swap: %w", first+1, err)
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
	refusal, refused, what, err := preflightCopySwapPlan(ctx, pool, report, first, opts)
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
// admission runs it. A refusal is the whole-plan result the run ends in,
// every shape cause listed. The preflight writes nothing (ST-6).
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
// shape refusal with a cause outside the closed set, which wraps
// executor.ErrInvariantViolation, and nothing has been decided.
func AdmitPlanCopySwapPreflight(ctx context.Context, pool *pgxpool.Pool, report plan.Report, opts Options) (DesiredResult, bool, error) {
	first, routed := firstCopySwapStatement(report)
	if !routed {
		return DesiredResult{}, true, nil
	}
	if refusal, admitted := AdmitPlanCopySwapRoute(report, opts); !admitted {
		return refusal, false, nil
	}
	refusal, refused, _, err := preflightCopySwapPlan(ctx, pool, report, first, opts)
	if err != nil {
		return DesiredResult{}, false, fmt.Errorf("planned statement %d routes to copy-and-swap: %w", first+1, err)
	}
	return refusal, !refused, nil
}

// preflightCopySwapPlan runs the route's preflight for the plan's table
// under opts.CopySwap and, when it refuses, returns the whole-plan refusal
// naming planned statement first, with refused set. A non-nil error is a
// preflight that could not decide, and what says why in the words a
// stopped run's detail takes.
func preflightCopySwapPlan(ctx context.Context, pool *pgxpool.Pool, report plan.Report, first int, opts Options) (refusal DesiredResult, refused bool, what string, err error) {
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return DesiredResult{}, false, "the route's checkpoint store could not be opened", err
	}
	_, preflightErr := checkCopySwap(ctx, pool, store, report.Schema, report.Table, opts.CopySwap)
	if preflightErr == nil {
		return DesiredResult{}, false, "", nil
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
	return refusal, true, "", nil
}

// AdmitPlanCopySwapRoute is the gate desired-state admission asks first of
// a plan the router sends in part through copy-and-swap: while opts keep
// the route closed (CopySwapOptions.Enabled unset), the plan is refused
// whole, native statements included, with reason copy-and-swap-refused and
// cause copy-and-swap-not-enabled, naming the first routed statement,
// before anything is read or runs. [RunDesired] asks it before the route's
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
	return DesiredResult{Plan: report}.refused(copySwapNotEnabledRefusal(), fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, which is not enabled for this run: %s",
		first+1, report.Statements[first].SQL, copySwapNotEnabledDetail)), false
}

// AdmitPlanCopySwapPartitioning is [AdmitCopySwapPartitioning] for a
// desired-state plan: when a planned statement routes to
// copy-and-swap and the table is a partitioned parent, a partition, or part
// of an inheritance tree, it returns the whole-plan refusal [RunDesired]
// gives when the route's preflight refuses the table at admission — reason
// copy-and-swap-refused, cause copy-and-swap-partitioned (or the unlogged or
// forced row security cause the preflight decides first), the plan
// carried, and Causes listing every shape cause the table has — read from
// the live catalog on pool. It is how a desired-state dry run
// learns that refusal instead of previewing a plan the run turns down; like
// [AdmitCopySwapPartitioning] it claims nothing else the run's admission
// decides. A plan with no copy-and-swap statement, which a plan that
// creates its table never has, is admitted without a read. The boolean is
// false when it refuses, as for [AdmitPlan] and the opposite sense of
// [AdmitCopySwapPartitioning]; a non-nil error is a catalog read that could not
// finish, and nothing has been decided.
func AdmitPlanCopySwapPartitioning(ctx context.Context, pool *pgxpool.Pool, report plan.Report) (DesiredResult, bool, error) {
	first, routed := firstCopySwapStatement(report)
	if !routed {
		return DesiredResult{}, true, nil
	}
	preflightErr := preflight.CheckCopySwapPartitioning(ctx, pool, report.Schema, report.Table)
	if preflightErr == nil {
		return DesiredResult{}, true, nil
	}
	r, detail, err := classifyCopySwapPreflight(preflightErr)
	if err != nil {
		return DesiredResult{}, false, fmt.Errorf("planned statement %d routes to copy-and-swap: %w", first+1, err)
	}
	refusal, err := refuseCopySwapPlan(report, first, preflightErr, r, detail)
	if err != nil {
		return DesiredResult{}, false, fmt.Errorf("planned statement %d routes to copy-and-swap: %w", first+1, err)
	}
	return refusal, false, nil
}

// refuseCopySwapPlan is the whole-plan refusal for a table the route's
// preflight refused, naming the first planned statement that routes to it.
// A refusal for the table's shape lists every shape cause, as the
// imperative verdict does; a cause outside the closed set is an invariant
// violation, and nothing is refused.
func refuseCopySwapPlan(report plan.Report, first int, preflightErr error, r verdict.Refusal, detail string) (DesiredResult, error) {
	result := DesiredResult{Plan: report}.refused(r, fmt.Sprintf(
		"planned statement %d (%s) routes to copy-and-swap, whose preflight refused the table: %s; nothing was executed",
		first+1, report.Statements[first].SQL, detail))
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

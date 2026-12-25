package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// RowSecurityRequest is a desired file that declares row security, for
// RunDesiredWithRowSecurity.
type RowSecurityRequest struct {
	// Schema is the target schema the desired table lives in.
	Schema string
	// Desired is the parsed desired file, table definition and row security.
	Desired statement.DesiredWithRowSecurity
	// ExpectedFingerprint optionally pins the plan, as
	// DesiredRequest.ExpectedFingerprint does. The plan is the table
	// definition's plan, so it is the fingerprint
	// diffplan.PlanWithRowSecurity reported.
	ExpectedFingerprint string
	// AllowDestructive names the desired table, schema-qualified, to let
	// the table definition's destructive statements run, exactly as
	// DesiredRequest.AllowDestructive does for a table file: valid only with
	// ExpectedFingerprint, and applying to the table definition's plan alone.
	// It never reaches the row security, which this path does not change.
	AllowDestructive string
	// RefuseForeignKeys refuses the file whole, before anything is planned,
	// when its table declares a foreign key; see
	// RowSecurityForeignKeyVerdict. Off, foreign keys plan as usual.
	RefuseForeignKeys bool
}

// RunDesiredWithRowSecurity converges an existing table onto a desired file
// that declares row security when the live row security already matches the
// file and only the table definition differs. It runs the table definition's
// plan through RunDesired, so every statement keeps RunDesired's admission,
// per-statement gates, and committed-prefix semantics, and it never changes
// the table's row security.
//
// The row security is checked before and after. Before: the plan is derived
// with diffplan.PlanWithRowSecurity, and a file whose row security differs
// from the live table is refused before anything runs. A file that changes
// only the row security is converged by [RunRowSecurity] instead, which
// replaces it in one transaction; a file that changes both is refused on
// either path. A table that does not exist is refused too: RunRowSecurity
// creates it with its row security in one transaction. After: the
// run is executed only when the same comparison, derived again after the
// last commit, is empty. Another session can change the policies while the
// table plan runs; the run then reports that the row security no longer
// matches rather than claiming convergence, and every table statement stays
// committed. The comparison is made again even when the delegated run found
// nothing to do, since the table can change between the two plans. The
// delegated run only converges a table that exists: if the table is dropped
// before it plans, it is refused, so it is never created without its row
// security.
//
// A copy-and-swap run stopped on the table holds it here as it does in
// RunDesired: a file that plans nothing is refused with cause
// copy-and-swap-run-stopped rather than reported converged, and a plan
// meets the stopped run in the delegated run.
//
// The result-and-error contract is RunDesired's, and so are the holding of
// Options.RunLock, across both row security comparisons, and the progress
// Options.Progress receives; the tracker finishes once the row security
// has been compared again.
func RunDesiredWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, req RowSecurityRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	// INV: RF-12 — the one acknowledgement desired-state execution takes is
	// bound to a pinned plan, decided before any database work.
	if err := checkDesiredAllowDestructive(req.AllowDestructive, req.ExpectedFingerprint); err != nil {
		return DesiredResult{}, err
	}
	if req.RefuseForeignKeys {
		if v, refused := RowSecurityForeignKeyVerdict(req.Desired); refused {
			return DesiredResult{}.refused(plan.ForeignKeyRefusal(), v.Detail), nil
		}
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesiredWithRowSecurity(ctx, pool, req, opts, lock)
		})
}

// runDesiredWithRowSecurity is RunDesiredWithRowSecurity under lock, the
// run lock session holdRunLock took, nil when the run holds none; the
// delegated run confirms it before each statement.
func runDesiredWithRowSecurity(ctx context.Context, pool *pgxpool.Pool, req RowSecurityRequest, opts Options, lock *dbconn.RunLockSession) (result DesiredResult, err error) {
	report, err := diffplan.PlanWithRowSecurity(ctx, pool, req.Schema, req.Desired)
	if refused, ok := rowSecurityPlanRefusal(err); ok {
		return refused, nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	// The acknowledgement must name the table the file converges even when
	// nothing is left to run: a converged file is no reason to accept an
	// acknowledgement for another table.
	if err := CheckDesiredAllowDestructiveTable(req.AllowDestructive, report); err != nil {
		return DesiredResult{}, err
	}
	if len(report.Statements) == 0 {
		// A table that matches while a copy-and-swap run on it is stopped
		// is not converged, as RunDesired decides for an empty plan.
		refused, held, err := refuseEmptyPlanOverStoppedRun(ctx, pool, report)
		if err != nil {
			return DesiredResult{}, err
		}
		if held {
			return refused, nil
		}
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeExecuted,
			Detail:  "already converged: the live table and its row security match the desired file; nothing to run",
		}, nil
	}
	result, err = runDesired(ctx, pool, DesiredRequest{
		Schema: req.Schema, Desired: req.Desired.TableDefinition(), ForeignKeySchemas: req.Desired.ForeignKeySchemas(),
		ExpectedFingerprint: req.ExpectedFingerprint, AllowDestructive: req.AllowDestructive,
	}, opts, lock, refuseDroppedTable)
	if err != nil || result.Outcome != verdict.OutcomeExecuted {
		return result, err
	}
	// INV: ST-12 — executed only when the comparison the next run would
	// make, row security included, is empty after the last commit.
	convergence, err := verifyRowSecurityConverged(ctx, pool, req)
	if len(result.Plan.Statements) == 0 {
		// The table matched its definition when the delegated run planned,
		// so nothing ran. Another session changed the table since this run
		// planned, and may have changed the row security too.
		if err != nil {
			result.Outcome = verdict.OutcomeFailed
			result.Convergence = &convergence
			result.Detail = fmt.Sprintf("nothing was executed: the table already matches its definition, but the file as a whole does not match: %v", err)
			return result, err
		}
		result.Detail = "already converged: the live table and its row security match the desired file; nothing to run"
		return result, nil
	}
	result.Convergence = &convergence
	if err != nil {
		return result.unproven(len(result.Plan.Statements), err)
	}
	result.Detail = fmt.Sprintf("converged: all %d planned statements committed, a fresh plan is empty, and the row security still matches the file", len(result.Plan.Statements))
	return result, nil
}

// refuseDroppedTable refuses a delegated run whose plan finds the table
// missing: the table definition on its own would create the table without
// its row security, so the table is left for the executor that creates it
// with its row security in one transaction.
func refuseDroppedTable(report plan.Report) DesiredResult {
	return DesiredResult{}.refused(plan.RowSecurityMissingTableRefusal(),
		fmt.Sprintf("%s.%s was dropped after its row security was compared; create it with its row security through migrate.RunRowSecurity; nothing was executed", report.Schema, report.Table))
}

// rowSecurityPlanRefusal classifies a planning error that refuses the run
// before anything executes. A row security delta is refused because this
// path never changes row security; a missing table because the executor
// creates it together with its row security.
func rowSecurityPlanRefusal(err error) (DesiredResult, bool) {
	var review *diffplan.RowSecurityReviewRequired
	switch {
	case err == nil:
		return DesiredResult{}, false
	case errors.As(err, &review):
		return DesiredResult{}.refused(plan.RowSecurityReviewRefusal(),
			fmt.Sprintf("%v; the row security differs from the file, and this path changes only the table: converge the row security first with migrate.RunRowSecurity, which refuses it under the table's lock while a copy-and-swap run is stopped on the table; nothing was executed", err)), true
	case errors.Is(err, schemadiff.ErrTableNotFound):
		return DesiredResult{}.refused(plan.RowSecurityMissingTableRefusal(),
			fmt.Sprintf("%v; create the table with its row security through migrate.RunRowSecurity; nothing was executed", err)), true
	}
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), true
	}
	return DesiredResult{}, false
}

// verifyRowSecurityConverged derives the row-security plan again and returns
// a nil error only when it is empty: the table matches its definition and
// the live row security still matches the file.
func verifyRowSecurityConverged(ctx context.Context, pool *pgxpool.Pool, req RowSecurityRequest) (Convergence, error) {
	again, err := diffplan.PlanWithRowSecurity(ctx, pool, req.Schema, req.Desired)
	if _, ok := errors.AsType[*diffplan.RowSecurityReviewRequired](err); ok {
		return Convergence{Status: ConvergenceUnverifiable},
			fmt.Errorf("%w: the row security on %s.%s no longer matches the file: %w", ErrNotConverged, req.Schema, req.Desired.Table(), err)
	}
	if err != nil {
		return Convergence{Status: ConvergenceUnverifiable}, fmt.Errorf("derive the plan again to verify convergence: %w", err)
	}
	if len(again.Statements) == 0 {
		return Convergence{Status: ConvergenceVerified}, nil
	}
	remaining := make([]string, len(again.Statements))
	for i, ps := range again.Statements {
		remaining[i] = ps.SQL
	}
	return Convergence{Status: ConvergenceRemaining, Remaining: &again},
		fmt.Errorf("%w; a rerun would plan: %s", ErrNotConverged, strings.Join(remaining, "; "))
}

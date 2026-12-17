package migrate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// EnumTypeRequest names the inputs to [RunDesiredEnumType]. Zero-value
// fields are invalid: the schema must be set, and the desired state must
// come from [statement.ParseDesiredFile].
type EnumTypeRequest struct {
	// Schema is the schema the enum type lives in.
	Schema string
	// Desired is the parsed desired enum type.
	Desired statement.DesiredEnumType
	// ExpectedFingerprint optionally pins the plan, as
	// DesiredRequest.ExpectedFingerprint does.
	ExpectedFingerprint string
}

// RunDesiredEnumType converges one enum type onto its desired file: derive
// the plan with [diffplan.PlanEnumType], admit it as a whole, then run each
// planned statement back through the full [Run] pipeline. A type the schema
// lacks is created by one CREATE TYPE ... AS ENUM, which checks the role may
// create in the schema and confirms before the commit that it created exactly
// the declared type. A live type gains each missing label by an ALTER TYPE
// ... ADD VALUE, which resolves the type, checks the role may alter it, and
// confirms before each commit that the label reached that type. Each label
// commits on its own; a later refusal or failure leaves the earlier labels
// added, and the verdicts say how far the run got.
//
// A live label the file no longer lists stays on the type, since PostgreSQL
// cannot drop one; the plan's advisories name it and nothing touches it. A
// name that holds another kind of type, a file that reorders the live
// labels, and a file that lists a new label in place of a live one are
// refused before anything runs, as is a
// plan whose fingerprint is not the pinned one. Convergence is verified,
// not assumed: after the last label commits, the plan is derived again and
// the run is executed only when it is empty and keeps no label the reviewed
// plan did not.
//
// The result-and-error contract, the rejection of every acknowledgement,
// the holding of Options.RunLock, and the progress reporting are
// RunDesired's. RunDesiredEnumType does not
// close the pool.
func RunDesiredEnumType(ctx context.Context, pool *pgxpool.Pool, req EnumTypeRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesiredEnumType(ctx, pool, req, opts, lock)
		})
}

// runDesiredEnumType is RunDesiredEnumType under lock, the run lock session
// holdRunLock took, nil when the run holds none; executePlan confirms it
// before each statement.
func runDesiredEnumType(ctx context.Context, pool *pgxpool.Pool, req EnumTypeRequest, opts Options, lock *dbconn.RunLockSession) (DesiredResult, error) {
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	replan := func(ctx context.Context) (plan.Report, error) {
		return diffplan.PlanEnumType(ctx, pool, req.Schema, req.Desired)
	}
	report, err := replan(ctx)
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	opts.logger().Debug("desired enum type plan derived",
		"schema", report.Schema, "type", report.Type,
		"statements", len(report.Statements), "fingerprint", report.Fingerprint)
	opts.startProgress(len(report.Statements))
	if len(report.Statements) == 0 {
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeExecuted,
			Detail:  convergedEnumTypeDetail(report),
		}, nil
	}
	if refused, ok := AdmitPlan(DesiredRequest{ExpectedFingerprint: req.ExpectedFingerprint}, report); !ok {
		return refused, nil
	}
	// INV: ST-12 — a label the fresh plan keeps that the reviewed plan did
	// not was added behind the run, so the type is not the one reviewed.
	verify := func(ctx context.Context) (plan.Report, error) {
		again, err := replan(ctx)
		if err != nil {
			return again, err
		}
		if added := labelsKeptSince(report, again); len(added) > 0 {
			return again, fmt.Errorf("enum type %s.%s carries %s, which neither the file nor the reviewed plan lists, so the type changed during the run",
				report.Schema, report.Type, strings.Join(added, ", "))
		}
		return again, nil
	}
	return executePlan(ctx, pool, report, opts, lock, "", "", verify)
}

// labelsKeptSince returns the subjects of the enum-label-kept advisories in
// again that reviewed does not carry: labels the file does not list that
// appeared on the type after the reviewed plan was derived.
func labelsKeptSince(reviewed, again plan.Report) []string {
	var added []string
	for _, a := range again.Advisories {
		if a.Kind == schemadiff.AdvisoryEnumLabelKept && !slices.Contains(reviewed.Advisories, a) {
			added = append(added, a.Subject())
		}
	}
	return added
}

// convergedEnumTypeDetail says why a type's plan has nothing to run: the
// type carries every label the file lists, and, when the file dropped live
// labels, that PostgreSQL keeps them.
func convergedEnumTypeDetail(report plan.Report) string {
	const converged = "already converged: the live enum type carries every label the file lists; nothing to run"
	kept := make([]string, 0, len(report.Advisories))
	for _, a := range report.Advisories {
		if a.Kind == schemadiff.AdvisoryEnumLabelKept {
			kept = append(kept, a.Subject())
		}
	}
	if len(kept) == 0 {
		return converged
	}
	return converged + "; PostgreSQL cannot drop an enum label, so the type keeps " + strings.Join(kept, ", ") +
		", which the file no longer lists"
}

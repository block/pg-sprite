package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ExtensionRequest names the inputs to [RunDesiredExtension]. Zero-value
// fields are invalid: the schema must be set, and the desired state must
// come from [statement.ParseDesiredFile].
type ExtensionRequest struct {
	// Schema is the target schema: where the extension's objects are
	// created when the file places them in no schema and the extension's
	// control file leaves the choice to the statement.
	Schema string
	// Desired is the parsed desired extension.
	Desired statement.DesiredExtension
	// ExpectedFingerprint optionally pins the plan, as
	// DesiredRequest.ExpectedFingerprint does.
	ExpectedFingerprint string
}

// RunDesiredExtension converges one extension onto its desired file: derive
// the plan with [diffplan.PlanExtension], admit it as a whole, then run its
// statement back through the full [Run] pipeline. An extension the database
// lacks is installed by one CREATE EXTENSION, which confirms before the
// commit that it installed exactly the declared extension in the planned
// schema. An installed extension that holds the schema and version the file
// declares needs nothing.
//
// An installed extension in another schema or at another version, an
// extension the server does not offer, and one that requires an extension
// the database lacks are refused before anything runs, as is a plan whose
// fingerprint is not the pinned one. Convergence is verified, not assumed:
// after the create commits, the plan is derived again and the run is
// executed only when it is empty.
//
// The result-and-error contract, the rejection of every acknowledgement,
// and the progress reporting are RunDesired's. RunDesiredExtension does not
// close the pool.
func RunDesiredExtension(ctx context.Context, pool *pgxpool.Pool, req ExtensionRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesiredExtension(ctx, pool, req, opts, lock)
		})
}

// runDesiredExtension is RunDesiredExtension under lock, the run lock session
// holdRunLock took, nil when the run holds none; executePlan confirms it
// before each statement.
func runDesiredExtension(ctx context.Context, pool *pgxpool.Pool, req ExtensionRequest, opts Options, lock *dbconn.RunLockSession) (DesiredResult, error) {
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	replan := func(ctx context.Context) (plan.Report, error) {
		return diffplan.PlanExtension(ctx, pool, req.Schema, req.Desired)
	}
	report, err := replan(ctx)
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	opts.logger().Debug("desired extension plan derived",
		"schema", report.Schema, "extension", report.Extension,
		"statements", len(report.Statements), "fingerprint", report.Fingerprint)
	opts.startProgress(len(report.Statements))
	if len(report.Statements) == 0 {
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeExecuted,
			Detail:  "already converged: the extension is installed with every attribute the file declares; nothing to run",
		}, nil
	}
	if refused, ok := AdmitPlan(DesiredRequest{ExpectedFingerprint: req.ExpectedFingerprint}, report); !ok {
		return refused, nil
	}
	return executePlan(ctx, pool, report, opts, lock, "", "", replan)
}

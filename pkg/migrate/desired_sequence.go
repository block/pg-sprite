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

// SequenceRequest names the inputs to [RunDesiredSequence]. Zero-value
// fields are invalid: the schema must be set, and the desired state must
// come from [statement.ParseDesiredFile].
type SequenceRequest struct {
	// Schema is the schema the sequence lives in.
	Schema string
	// Desired is the parsed desired sequence.
	Desired statement.DesiredSequence
	// ExpectedFingerprint optionally pins the plan, as
	// DesiredRequest.ExpectedFingerprint does.
	ExpectedFingerprint string
}

// RunDesiredSequence converges one sequence onto its desired file: derive
// the plan with [diffplan.PlanSequence], admit it as a whole, then run its
// statement back through the full [Run] pipeline. A sequence the schema
// lacks is created by one CREATE SEQUENCE, which checks the role may create
// in the schema and confirms before the commit that it created exactly the
// declared sequence. A live sequence that holds the declared parameters needs
// nothing.
//
// A live sequence whose parameters differ from the file, and a name that
// holds a relation that is not a sequence, are refused before anything runs,
// as is a plan whose fingerprint is not the pinned one. Convergence is
// verified, not assumed: after the create commits, the plan is derived again
// and the run is executed only when it is empty.
//
// The result-and-error contract, the rejection of every acknowledgement,
// the holding of Options.RunLock, and the progress reporting are
// RunDesired's. RunDesiredSequence does not close the pool.
func RunDesiredSequence(ctx context.Context, pool *pgxpool.Pool, req SequenceRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesiredSequence(ctx, pool, req, opts, lock)
		})
}

// runDesiredSequence is RunDesiredSequence under lock, the run lock session holdRunLock took, nil when
// the run holds none; executePlan confirms it before each statement.
func runDesiredSequence(ctx context.Context, pool *pgxpool.Pool, req SequenceRequest, opts Options, lock *dbconn.RunLockSession) (DesiredResult, error) {
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	replan := func(ctx context.Context) (plan.Report, error) {
		return diffplan.PlanSequence(ctx, pool, req.Schema, req.Desired)
	}
	report, err := replan(ctx)
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	opts.logger().Debug("desired sequence plan derived",
		"schema", report.Schema, "sequence", report.Sequence,
		"statements", len(report.Statements), "fingerprint", report.Fingerprint)
	opts.startProgress(len(report.Statements))
	if len(report.Statements) == 0 {
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeExecuted,
			Detail:  "already converged: the live sequence holds every parameter the file declares; nothing to run",
		}, nil
	}
	if refused, ok := AdmitPlan(DesiredRequest{ExpectedFingerprint: req.ExpectedFingerprint}, report); !ok {
		return refused, nil
	}
	return executePlan(ctx, pool, report, opts, lock, "", "", replan)
}

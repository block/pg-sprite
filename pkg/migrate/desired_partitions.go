package migrate

import (
	"context"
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

// PartitionsRequest names the inputs to [RunDesiredPartitions]. Zero-value
// fields are invalid: the schema must be set, and the desired state must
// come from [statement.ParseDesiredFile].
type PartitionsRequest struct {
	// Schema is the schema the parent and its declared partitions live in.
	Schema string
	// Desired is the parsed desired partitions file.
	Desired statement.DesiredPartitions
	// ExpectedFingerprint optionally pins the plan, as
	// DesiredRequest.ExpectedFingerprint does.
	ExpectedFingerprint string
}

// RunDesiredPartitions converges a partitioned table onto its desired
// partitions file: derive the plan with [diffplan.PlanPartitions], admit it
// as a whole, then run each planned CREATE TABLE ... PARTITION OF back
// through the full [Run] pipeline, which runs it as the online create of a
// partition: the table is created standalone with LIKE the parent and
// attached online, so the parent is never locked against reads or writes.
// Each partition commits on its own; a later refusal or failure leaves the
// earlier partitions created, and the verdicts say how far the run got.
//
// The plan never drops, detaches, or re-bounds a partition: a live
// partition the file does not declare, and a declared one the parent has
// under another bound, are the plan's advisories and nothing touches them.
// A missing parent, a parent that is not partitioned, a partition to create
// beside a DEFAULT partition, and a declared bound that overlaps a live
// partition's are refused before anything runs, as is a plan whose
// fingerprint is not the pinned one. Convergence is verified, not assumed:
// after the last partition commits, the plan is derived again and the run
// is executed only when it is empty.
//
// The result-and-error contract, the rejection of every acknowledgement,
// the holding of Options.RunLock, and the progress reporting are
// RunDesired's. RunDesiredPartitions does not close the pool.
func RunDesiredPartitions(ctx context.Context, pool *pgxpool.Pool, req PartitionsRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesiredPartitions(ctx, pool, req, opts, lock)
		})
}

// runDesiredPartitions is RunDesiredPartitions under lock, the run lock session holdRunLock took, nil when
// the run holds none; executePlan confirms it before each statement.
func runDesiredPartitions(ctx context.Context, pool *pgxpool.Pool, req PartitionsRequest, opts Options, lock *dbconn.RunLockSession) (DesiredResult, error) {
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	replan := func(ctx context.Context) (plan.Report, error) {
		return diffplan.PlanPartitions(ctx, pool, req.Schema, req.Desired)
	}
	report, err := replan(ctx)
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	opts.logger().Debug("desired partitions plan derived",
		"schema", report.Schema, "table", report.Table,
		"statements", len(report.Statements), "fingerprint", report.Fingerprint)
	opts.startProgress(len(report.Statements))
	if len(report.Statements) == 0 {
		return DesiredResult{
			Plan:    report,
			Outcome: verdict.OutcomeExecuted,
			Detail:  convergedPartitionsDetail(report),
		}, nil
	}
	if refused, ok := AdmitPlan(DesiredRequest{ExpectedFingerprint: req.ExpectedFingerprint}, report); !ok {
		return refused, nil
	}
	return executePlan(ctx, pool, report, opts, lock, "", "", replan)
}

// convergedPartitionsDetail says why a partitions plan has nothing to run:
// the parent has every partition the file declares, and, when it carries
// partitions the file does not describe, that the plan leaves them alone.
func convergedPartitionsDetail(report plan.Report) string {
	const converged = "already converged: the live table has every partition the file declares; nothing to run"
	var undeclared, moved []string
	for _, a := range report.Advisories {
		switch a.Kind {
		case schemadiff.AdvisoryPartitionUndeclared:
			undeclared = append(undeclared, a.Partition)
		case schemadiff.AdvisoryPartitionBoundDiffers:
			moved = append(moved, a.Partition)
		}
	}
	detail := converged
	if len(undeclared) > 0 {
		detail += "; it also has " + strings.Join(undeclared, ", ") + ", which the file does not declare and the plan never drops"
	}
	if len(moved) > 0 {
		detail += "; the live bound of " + strings.Join(moved, ", ") + " differs from the file's, and the plan never re-bounds a partition"
	}
	return detail
}

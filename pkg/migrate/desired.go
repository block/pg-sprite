package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// stoppedBeforeVerdict is the committed-prefix wording for a statement the
// pipeline stopped on without reaching a verdict: unlike a failed verdict,
// nothing about the statement was executed.
const stoppedBeforeVerdict = "stopped before a verdict; nothing about it was executed"

// ErrForceNotSupported is returned by [RunDesired] when Options.Force is
// set: the force acknowledgement applies to the imperative front door
// only — desired-state execution never runs a submitted form blind. It is
// a sentinel so an embedder can tell the unsupported option apart from an
// operational failure with [errors.Is].
var ErrForceNotSupported = errors.New(
	"the force acknowledgement applies to the imperative front door only; desired-state execution never runs a submitted form blind")

// ErrNotConverged is returned by [RunDesired] when every planned statement
// committed but a plan derived again from the live table afterwards is not
// empty: the table still differs from the desired schema, so the run cannot
// report it converged. The committed statements stay in effect; the error
// names the statements a rerun would plan.
var ErrNotConverged = errors.New("every planned statement committed but the table still differs from the desired schema")

// DesiredRequest names the inputs to [RunDesired]. Zero-value fields are
// invalid: the schema must be set, and the desired state must come from
// [statement.ParseDesired] — the zero DesiredSchema is refused.
type DesiredRequest struct {
	// Schema is the target schema the desired table lives in.
	Schema string
	// Desired is the parsed desired-state schema for the table.
	Desired statement.DesiredSchema
	// ForeignKeySchemas names the schemas, other than Schema, that a
	// desired foreign key may reference a table in; see
	// diffplan.Request.ForeignKeySchemas. Empty admits none.
	ForeignKeySchemas []string
	// RefuseForeignKeys refuses a plan that adds a foreign key, with reason
	// foreign-key-refused, before anything runs; see
	// diffplan.Request.RefuseForeignKeys. Off, foreign keys plan as usual.
	RefuseForeignKeys bool
	// ExpectedFingerprint optionally pins the plan: when set, the plan
	// derived at execution time must carry exactly this fingerprint
	// (plan.Report.Fingerprint) or nothing runs. It is how a caller that
	// had a plan reviewed enforces that the plan the reviewer approved is
	// the plan that executes; empty skips the check.
	ExpectedFingerprint string
	// AllowDestructive lets a plan that drops live structure run: it names
	// the desired table, schema-qualified. It is valid only with
	// ExpectedFingerprint, so it covers the destructive statements of the
	// reviewed plan and no others: without a fingerprint the request fails
	// with [ErrAllowDestructiveNeedsFingerprint] before any database work,
	// and another table fails with [ErrAllowDestructiveMismatch] before
	// anything runs. Each destructive statement then runs through [Run] with
	// the acknowledgement it needs, so Run's per-statement gate, audit
	// record, and AllowedDestructive verdict apply unchanged; a dropped index
	// runs as DROP INDEX CONCURRENTLY, except a partitioned table's index,
	// which also needs AcceptBlocking. It is separate from
	// Options.AllowDestructive, which desired-state execution still rejects.
	AllowDestructive string
	// AcceptBlocking lets the reviewed plan drop an index of a partitioned
	// table, which PostgreSQL cannot drop concurrently: it names the desired
	// table, schema-qualified, and accepts that the plan's plain DROP INDEX
	// takes ACCESS EXCLUSIVE on the table, every partition, and every
	// partition's index for as long as it runs. It lifts that refusal and no
	// other. It is valid only with ExpectedFingerprint and AllowDestructive
	// ([ErrAcceptBlockingNeedsReviewedDrop] before any database work
	// otherwise), and with a brief budget whose statement timeout is longer
	// than its lock timeout; another table fails with
	// [ErrAcceptBlockingMismatch] before anything runs. The drop runs in one
	// engine-owned transaction under that budget, and a run that commits one
	// ends executed-without-online-safety. It is separate from
	// Options.AcceptBlocking, which desired-state execution still rejects.
	AcceptBlocking string
}

// DesiredResult is the aggregate report for one desired-state execution:
// the plan that was derived, the verdict of every statement that was
// attempted, and the overall outcome.
//
// Verdicts[i] is the verdict of Plan.Statements[i]; fewer verdicts than
// planned statements means execution stopped and the remaining statements
// were never attempted. The committed prefix is read from the verdicts:
// every executed verdict committed in full, and a failed verdict's own
// ExecutedSQL discloses the committed steps inside the statement that
// failed. Whether anything changed is read from the plan: an executed
// outcome with empty Plan.Statements is the no-op signal — the live table
// already matched the desired schema and nothing ran.
type DesiredResult struct {
	// Plan is the convergence plan derived at execution time; empty
	// Plan.Statements means the live table already matched the desired
	// schema.
	Plan plan.Report `json:"plan"`
	// Verdicts are the per-statement verdicts, in plan order, one per
	// attempted statement.
	Verdicts []verdict.Verdict `json:"verdicts,omitempty"`
	// Outcome is what happened overall: executed when every planned
	// statement committed and, for an existing table, a plan derived
	// again afterwards is empty (or there was nothing to run), refused
	// when the plan or one of its statements was refused and execution
	// stopped, failed when execution stopped on an operational error. A failed result whose stopping
	// statement has no verdict means the pipeline stopped before reaching
	// one — nothing about that statement was executed; a failed verdict
	// means the statement was attempted and failed. A failed result with
	// an executed verdict for every planned statement means everything
	// committed but convergence could not be verified. Detail says which.
	Outcome verdict.Outcome `json:"outcome"`
	// Reason is the typed refusal cause; empty unless Outcome is refused.
	Reason verdict.Reason `json:"reason,omitempty"`
	// Class identifies how a consumer routes a refusal; empty unless
	// Outcome is refused.
	Class verdict.Class `json:"class,omitempty"`
	// Owner identifies who owns work with no online-safety problem; present
	// exactly when Class is no-online-safety-problem.
	Owner verdict.Owner `json:"owner,omitempty"`
	// Cause narrows the refusal reason to its typed discriminator, the
	// same token the statement verdict would carry: the copy-and-swap
	// gate or preflight cause of a whole-plan refusal at admission, the
	// changed-foreign-key, column-first-foreign-key, or
	// undeclarable-foreign-key cause of a declarative-foreign-key refusal at
	// admission, or the cause of the
	// statement verdict that stopped execution. Empty when
	// the reason has none or Outcome is not refused.
	Cause verdict.Cause `json:"cause,omitempty"`
	// Causes is set on a copy-and-swap-refused result whose preflight
	// refused the table's shape, at admission or at a statement's own
	// preflight during execution: every shape cause the table has, in the
	// order the preflight decides them, so the first is Cause and carries
	// Class, as on the imperative verdict, followed by the environment
	// causes a preview found, each marked Advisory, as a live run's
	// verdict lists them. Empty for every other result.
	Causes []verdict.RefusalCause `json:"causes,omitempty"`
	// PartitionedIndexes is set on a result refused with cause
	// partitioned-index-rebuild and names the partitioned indexes the
	// plan's retypes would rebuild, as the statement verdict's field of the
	// same name does. Empty for every other result.
	PartitionedIndexes []preflight.PartitionedIndex `json:"partitioned_indexes,omitempty"`
	// Detail is the human explanation: why refused, what committed, or
	// that there was nothing to do.
	Detail string `json:"detail,omitempty"`
	// Convergence is what the plan derived again after the last commit
	// found; present exactly when every planned statement for an existing
	// table committed, so a failed result carrying it committed everything
	// and a converged one proved it.
	Convergence *Convergence `json:"convergence,omitempty"`
	// RunLockHolders names the sessions that held the caller-named run lock
	// when the run was refused with reason run-lock-held; empty for every
	// other result.
	RunLockHolders []verdict.RunLockHolder `json:"run_lock_holders,omitempty"`
}

// ConvergenceStatus is what the plan derived again after a desired-state
// run's last commit found.
type ConvergenceStatus string

const (
	// ConvergenceVerified means the fresh plan is empty: the table matches
	// the desired schema.
	ConvergenceVerified ConvergenceStatus = "converged"
	// ConvergenceRemaining means the fresh plan is not empty: the table
	// still differs, and Convergence.Remaining is what a rerun would run.
	ConvergenceRemaining ConvergenceStatus = "not-converged"
	// ConvergenceUnverifiable means the fresh plan could not be derived, so
	// the run can prove neither outcome.
	ConvergenceUnverifiable ConvergenceStatus = "unverifiable"
)

// Convergence is the outcome of deriving the plan again after every
// planned statement committed.
type Convergence struct {
	// Status is what the fresh plan found.
	Status ConvergenceStatus `json:"status"`
	// Remaining is the fresh plan, what a rerun would execute; present
	// exactly when Status is not-converged.
	Remaining *plan.Report `json:"remaining,omitempty"`
}

// refused returns r as a refused result carrying the classified refusal and
// its explanation. It is the one path from a refusal onto DesiredResult, so
// a site cannot set a reason without a class.
func (r DesiredResult) refused(ref verdict.Refusal, detail string) DesiredResult {
	// INV: RF-7 — class, owner, and cause come from the proof, never from
	// the site.
	r.Outcome = verdict.OutcomeRefused
	r.Reason, r.Class, r.Owner, r.Cause = ref.Reason(), ref.Class(), ref.Owner(), ref.Cause()
	r.Detail = detail
	return r
}

// RunDesired converges one live table onto its desired-state schema:
// derive the convergence plan with [diffplan.Plan], admit the plan as a
// whole, then execute each planned statement back through the full [Run]
// pipeline — fresh introspection, classification, and routing per
// statement, so a statement that became unsafe after planning refuses
// instead of running — stopping at the first refusal or failure.
//
// A table that does not exist yet takes the greenfield create path
// instead: the plan is the desired schema itself, and after the same
// whole-plan admission the executor's create path verifies the name is
// free and the role can create in the schema, then runs the CREATE TABLE
// and the index builds as brief bounded steps. An occupied name is a typed
// [verdict.ReasonCreateCollision] refusal — the caller re-derives the plan
// against the live catalog rather than assuming the occupant's shape. A
// copy-and-swap run stopped on a table of that name, whose source was
// dropped while its checkpoint row and shadow stayed, refuses the create
// with cause copy-and-swap-run-stopped before anything runs: the row
// describes the dropped table, and a table created beside it would meet it.
//
// Plan-time admission is all-or-nothing: a plan that contains a
// destructive statement without the request's destructive acknowledgement,
// routes any statement away from execution, or
// does not match the pinned fingerprint is refused before anything runs,
// and so is a plan that routes a statement through copy-and-swap when that
// route's preflight refuses the table or the server as they stand now. A plan
// that builds an index on a partitioned table, or adds a primary key,
// unique constraint or foreign key to one as the partitioned key or
// foreign key build, stops whole, with
// [ErrConnectionRequired] or a [PartitionedIndexConnectionMismatchError], when
// Options.Connection is unset or reaches another database than the pool. A
// plan whose partitioned key build the live catalog already refuses, for a
// partition key column the key leaves out, is refused before anything runs
// ([AdmitPlanPartitionedKeys]), and a plan whose partitioned foreign key
// build would refuse the referenced table or the partition tree is refused or stopped whole by the build's own catalog
// checks ([AdmitPlanPartitionedForeignKeys]), and so is a plan whose online
// partitioned retype would refuse a partition's index it cannot carry across
// ([AdmitPlanPartitionedRetypes]). An empty plan is executed with
// nothing to run, unless the table has a copy-and-swap run stopped short of
// done: its shape may match only because that run swapped it in, so it is
// refused with cause
// copy-and-swap-run-stopped and the stopped statement is finished through
// [Run]. Execution-time semantics are committed-prefix: once statements start
// running, an executed statement stays committed even when a later one
// refuses or fails, and the result's verdicts disclose exactly how far
// convergence got.
//
// Convergence of an existing table is verified, not assumed: after the
// last statement commits, the plan is derived again from the live table,
// and the run is executed only when that plan is empty. A non-empty plan
// returns the failed result with [ErrNotConverged], naming what a rerun
// would plan; a failure to derive it returns the failed result with that
// error. Either way every statement stays committed. The greenfield path
// is not re-planned: deriving a plan for an existing table builds the
// desired side in a scratch schema, which needs CREATE on the database,
// and a create needs only CREATE in its own schema. A create runs the
// desired file's own statements and verifies every name it claims before
// it reports, which is its proof instead.
//
// The result-and-error contract mirrors [Run]'s three shapes. A refusal —
// at plan admission or on a mid-plan statement — returns the result with a
// nil error. An execution failure returns the failed result together with
// the operational error. An error with a zero result means the pipeline
// stopped before planning or executing anything.
//
// Every typed acknowledgement in the options — Options.Force, AcceptBlocking,
// AllowDestructive, CopySwap.Restart and CopySwap.BlockWrites — is rejected
// with its own sentinel, the first set in that order when several are, before
// the policy is validated: each accepts a loss for one statement the operator
// wrote, and the declarative front door runs statements the plan derived. A
// blocking, force-worthy, restarted or offline change belongs on the
// imperative front door where the operator states it explicitly.
// [Options.WithoutAcknowledgements] is the policy with all of them cleared.
//
// The acknowledgements desired-state execution takes are on the request:
// [DesiredRequest.AllowDestructive], which is valid only with
// ExpectedFingerprint; each destructive statement of the pinned plan then
// runs through [Run] with the acknowledgement it needs. And
// [DesiredRequest.AcceptBlocking], valid only beside both, which lets the
// plan's drop of a partitioned table's index run as the blocking DROP INDEX
// under the brief budget; a run that commits one is
// executed-without-online-safety.
//
// Every planned statement runs back through [Run], so Run's note on the
// pool's search_path applies to the pool passed here.
//
// With Options.Progress set, RunDesired reports to it as a run whose steps
// are the planned statements: the tracker stays pending while the plan is
// derived, starts with operation admitting for as many steps as the plan
// has statements, reports planned statement N as step N while it executes
// — with the detail Run reports for a statement of its own — and finishes
// as RunDesired returns: finished for an executed result, failed for a
// refused or failed one. A create reports each statement of the desired
// file as its step.
//
// With Options.RunLock set, RunDesired holds that lock for the whole call,
// as the field describes: taken and confirmed from the pool before the plan
// is derived, confirmed again before each planned statement runs, and
// released as RunDesired returns. A key other sessions hold for the whole
// wait is a whole-run refusal with reason run-lock-held whose
// RunLockHolders names them.
//
// RunDesired does not close the pool; one pool serves any number of calls.
func RunDesired(ctx context.Context, pool *pgxpool.Pool, req DesiredRequest, opts Options) (result DesiredResult, err error) {
	defer func() { opts.finishProgress(result.Outcome, err) }()
	// The acknowledgements are rejected before the lock is taken, so a
	// request that can never run waits for nothing.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	return holdRunLock(ctx, pool, opts, runLockHeldResult, DesiredResult.runLockLost,
		func(ctx context.Context, lock *dbconn.RunLockSession) (DesiredResult, error) {
			return runDesired(ctx, pool, req, opts, lock, nil)
		})
}

// runDesired is RunDesired under lock, the run lock session holdRunLock
// took, nil when the run holds none. When refuseMissing is set, the run only
// converges a table that exists: a plan that finds the table missing
// returns refuseMissing's result instead of taking the create path, and
// nothing runs. The check is on the plan this run derives and executes, so
// a table dropped after the caller last looked is still never created.
func runDesired(ctx context.Context, pool *pgxpool.Pool, req DesiredRequest, opts Options, lock *dbconn.RunLockSession, refuseMissing func(plan.Report) DesiredResult) (DesiredResult, error) {
	// The acknowledgements are rejected before the policy is validated, so
	// a caller that left two set gets the first one's sentinel rather than
	// the validation error for the pair.
	// INV: RF-12 — desired-state execution takes no acknowledgement in
	// Options.
	if err := rejectDesiredAcks(opts); err != nil {
		return DesiredResult{}, err
	}
	if err := opts.validate(); err != nil {
		return DesiredResult{}, err
	}
	// INV: RF-12 — the acknowledgements desired-state execution takes are
	// bound to a pinned plan, decided before any database work.
	if err := checkDesiredAllowDestructive(req.AllowDestructive, req.ExpectedFingerprint); err != nil {
		return DesiredResult{}, err
	}
	if err := checkDesiredAcceptBlocking(req, opts); err != nil {
		return DesiredResult{}, err
	}
	report, err := diffplan.Plan(ctx, pool, diffplan.Request{Schema: req.Schema, Desired: req.Desired, ForeignKeySchemas: req.ForeignKeySchemas, RefuseForeignKeys: req.RefuseForeignKeys})
	if ref, ok := desiredRunRefusal(err); ok {
		return DesiredResult{}.refused(ref, fmt.Sprintf("%v; nothing was planned or executed", err)), nil
	}
	if err != nil {
		return DesiredResult{}, err
	}
	if err := CheckDesiredAllowDestructiveTable(req.AllowDestructive, report); err != nil {
		return DesiredResult{}, err
	}
	if err := checkDesiredAcceptBlockingTable(req.AcceptBlocking, report); err != nil {
		return DesiredResult{}, err
	}
	opts.logger().Debug("desired plan derived",
		"schema", report.Schema, "table", report.Table,
		"statements", len(report.Statements), "fingerprint", report.Fingerprint)
	opts.startProgress(len(report.Statements))

	// An already-converged table resolves before admission: an empty plan
	// carries no plan identity for a pinned fingerprint to verify (every
	// empty plan hashes alike), and nothing runs either way — which is all
	// a pin protects. Checking the pin first would refuse a legitimate
	// re-run of an approved plan that already converged. A table that
	// matches only because a stopped copy-and-swap run swapped its shape in
	// is not converged: the run's row and what it still holds stand with
	// nothing planned to finish them. A non-empty plan meets a stopped run
	// in Run, statement by statement, and in the index drop that runs
	// outside it.
	if len(report.Statements) == 0 {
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
			Detail:  "already converged: the live table matches the desired schema; nothing to run",
		}, nil
	}
	tableMissing := report.TableExists != nil && !*report.TableExists
	if tableMissing && refuseMissing != nil {
		return refuseMissing(report), nil
	}
	if refused, ok := AdmitPlan(req, report); !ok {
		return refused, nil
	}
	if tableMissing {
		// The table does not exist: the plan is the desired schema itself
		// and converging it means creating the table. The create path runs
		// the whole plan through the executor's greenfield sequence — the
		// per-statement Run pipeline executePlan runs states facts about an existing
		// table and its gate refuses CREATE TABLE outright.
		return runCreate(ctx, pool, req, report, opts, lock)
	}
	stopped, admitted, err := admitCopySwap(ctx, pool, report, opts)
	if err != nil {
		return stopped, err
	}
	if !admitted {
		return stopped, nil
	}
	stopped, admitted, err = admitPartitionedIndexBuild(ctx, pool, report, opts)
	if err != nil {
		return stopped, err
	}
	if !admitted {
		return stopped, nil
	}
	stopped, admitted, err = AdmitPlanPartitionedKeys(ctx, pool, report)
	if err != nil {
		return stopped, err
	}
	if !admitted {
		return stopped, nil
	}
	stopped, admitted, err = AdmitPlanPartitionedForeignKeys(ctx, pool, report)
	if err != nil {
		return stopped, err
	}
	if !admitted {
		return stopped, nil
	}
	stopped, admitted, err = AdmitPlanPartitionedRetypes(ctx, pool, report)
	if err != nil {
		return stopped, err
	}
	if !admitted {
		return stopped, nil
	}

	return executePlan(ctx, pool, report, opts, lock, req.AllowDestructive, req.AcceptBlocking, func(ctx context.Context) (plan.Report, error) {
		return diffplan.Plan(ctx, pool, diffplan.Request{Schema: req.Schema, Desired: req.Desired, ForeignKeySchemas: req.ForeignKeySchemas, RefuseForeignKeys: req.RefuseForeignKeys})
	})
}

// executePlan runs every statement of an admitted plan back through [Run],
// in order, stopping at the first refusal or failure, and then verifies
// convergence with replan, the same planner that derived the plan.
//
// allowDestructive is the table name an admitted destructive acknowledgement
// carried, empty when the plan was admitted without one. A statement the
// plan marks destructive runs only with it, set for that statement alone,
// and a dropped index runs through its own concurrent path, or, for a
// partitioned table's index, through the accepted blocking drop when
// acceptBlocking names the table. Any other statement is refused by Run's
// gate as it would be on its own. A converged run that committed a blocking
// drop ends executed-without-online-safety rather than executed.
func executePlan(ctx context.Context, pool *pgxpool.Pool, report plan.Report, opts Options, lock *dbconn.RunLockSession, allowDestructive, acceptBlocking string, replan func(context.Context) (plan.Report, error)) (DesiredResult, error) {
	result := DesiredResult{Plan: report}
	for i, ps := range report.Statements {
		// INV: LK-6 — a run holding a run lock confirms it before each
		// statement, so a lost key stops the run at the next statement.
		if err := confirmRunLock(ctx, pool, lock); err != nil {
			result.Outcome = verdict.OutcomeFailed
			result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
			return result, fmt.Errorf("planned statement %d: %w", i+1, err)
		}
		st, err := statement.ParseOne(ps.SQL)
		if err != nil {
			// The planned SQL is engine-generated: a reparse failure is a
			// breach of the engine's own contract, not a database problem.
			result.Outcome = verdict.OutcomeFailed
			result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
			return result, fmt.Errorf("%w: planned statement %d is engine-generated SQL its own parser rejects: %w",
				executor.ErrInvariantViolation, i+1, err)
		}
		if ps.Destructive && allowDestructive == "" {
			// Admission refuses a destructive plan that carries no
			// acknowledgement, so reaching here is a breach of this
			// package's own contract; nothing about the statement runs.
			result.Outcome = verdict.OutcomeFailed
			result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
			return result, fmt.Errorf("%w: planned statement %d is destructive but the plan was admitted without the destructive acknowledgement",
				executor.ErrInvariantViolation, i+1)
		}
		if ps.Destructive && ps.Drops == nil {
			// The reviewed plan binds a drop to the definition of the
			// object it removes; a destructive statement that carries
			// none cannot be re-checked before it runs, so it does not.
			result.Outcome = verdict.OutcomeFailed
			result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
			return result, fmt.Errorf("%w: planned statement %d is destructive but carries no definition of what it drops",
				executor.ErrInvariantViolation, i+1)
		}
		if ps.Kind == schemadiff.ChangeRenameIndex && ps.Renames == nil {
			// The reviewed plan binds a rename to the definition of the
			// index it renames; one that carries none cannot be re-checked
			// before it runs, so it does not.
			result.Outcome = verdict.OutcomeFailed
			result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
			return result, fmt.Errorf("%w: planned statement %d renames an index but carries no definition of the index it renames",
				executor.ErrInvariantViolation, i+1)
		}
		var (
			v      verdict.Verdict
			runErr error
		)
		switch {
		case ps.Destructive && ps.Kind == schemadiff.ChangeDropIndex && ps.Execution == planner.ExecutionBlockingIndexDrop:
			v, runErr = dropPlannedPartitionedIndex(ctx, pool, report, ps, st, opts, acceptBlocking, i+1)
		case ps.Destructive && ps.Kind == schemadiff.ChangeDropIndex && ps.Execution == planner.ExecutionUnfinishedPartitionedIndexDrop:
			v, runErr = dropPlannedUnfinishedPartitionedIndex(ctx, pool, report, ps, st, opts, i+1)
		case ps.Destructive && ps.Kind == schemadiff.ChangeDropIndex:
			v, runErr = dropPlannedIndex(ctx, pool, report, ps, st, opts, i+1)
		case ps.Destructive:
			stmtOpts := opts
			stmtOpts.AllowDestructive = allowDestructive
			dropped, err := droppedWithReplacement(ps)
			if err != nil {
				result.Outcome = verdict.OutcomeFailed
				result.Detail = committedPrefixDetail(i, len(report.Statements), stoppedBeforeVerdict)
				return result, fmt.Errorf("planned statement %d: %w", i+1, err)
			}
			v, runErr = run(ctx, pool, st, stmtOpts, i+1, ps.Adopts, ps.Validates, dropped, ps.Renames)
		default:
			v, runErr = run(ctx, pool, st, opts, i+1, ps.Adopts, ps.Validates, ps.Drops, ps.Renames)
		}
		if runErr != nil {
			result.Outcome = verdict.OutcomeFailed
			// A zero verdict is Run's "stopped before reaching a verdict"
			// shape: nothing about the statement was executed, so the
			// detail must not call the statement failed.
			what := stoppedBeforeVerdict
			if v.Outcome != "" {
				result.Verdicts = append(result.Verdicts, v)
				what = failedWhat(v.Code)
			}
			result.Detail = committedPrefixDetail(i, len(report.Statements), what)
			return result, fmt.Errorf("planned statement %d: %w", i+1, runErr)
		}
		result.Verdicts = append(result.Verdicts, v)
		if v.Outcome == verdict.OutcomeRefused {
			return result.refusedAtExecution(v, i, len(report.Statements))
		}
	}
	// INV: ST-12 — executed only when a plan derived after the last commit
	// is empty.
	convergence, err := verifyConverged(ctx, replan)
	result.Convergence = &convergence
	if err != nil {
		return result.unproven(len(report.Statements), err)
	}
	result.Outcome = verdict.OutcomeExecuted
	result.Detail = fmt.Sprintf("converged: all %d planned statements committed and a fresh plan is empty", len(report.Statements))
	if ranWithoutOnlineSafety(result.Verdicts) {
		// The run's verdict is per run: one statement that committed under
		// the accepted blocking lock means the engine does not vouch for the
		// run's online safety.
		result.Outcome = verdict.OutcomeExecutedWithoutOnlineSafety
		result.Detail += "; the operator accepted the blocking lock of the partitioned index drop, which ran without an online-safety guarantee"
	}
	return result, nil
}

// verifyConverged derives the plan again from the live table (or type)
// with replan and returns a nil error only when it is empty. Every statement committing is not
// proof the table matches the desired schema: a statement can commit and
// leave the table short of what the plan modeled, and another session can
// change the table between the last commit and the end of the run. The
// fresh plan is the same comparison the next run would make, so a run
// reports converged only when its rerun would plan nothing. The returned
// Convergence states the outcome either way.
func verifyConverged(ctx context.Context, replan func(context.Context) (plan.Report, error)) (Convergence, error) {
	// INV: ST-12 — the fresh plan is the convergence proof.
	again, err := replan(ctx)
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

// unproven returns r as the failed result of a run whose n planned
// statements all committed but whose convergence check did not pass. The
// result is failed rather than executed because the run cannot claim what
// it was asked to do; the detail says every statement committed, so the
// caller does not read the failure as a rollback.
func (r DesiredResult) unproven(n int, err error) (DesiredResult, error) {
	r.Outcome = verdict.OutcomeFailed
	r.Detail = fmt.Sprintf("all %d planned statements committed and remain in effect, but convergence is unproven: %v", n, err)
	return r, err
}

// runCreate is the greenfield branch of desired-state execution: the plan's
// table does not exist, so converging it means creating it. The absence and
// creation-access proofs are minted here — in the session that executes, at
// the point of use — and the executor's create path runs the CREATE TABLE
// first and then the index builds, each as one brief bounded step.
//
// The result mirrors the convergence loop's shapes. A copy-and-swap run
// stopped on the table's name, an occupied target name, or a missing
// creation grant is a whole-plan refusal — nothing has executed. Once
// steps start committing, semantics are committed-prefix: a created table
// stays created when a later index build fails, the verdicts
// disclose exactly how far the create got, and a rerun re-derives the plan
// against the live catalog — which now sees the table — and converges the
// remainder through the alter loop.
func runCreate(ctx context.Context, pool *pgxpool.Pool, req DesiredRequest, report plan.Report, opts Options, lock *dbconn.RunLockSession) (DesiredResult, error) {
	result := DesiredResult{Plan: report}
	stopBefore := func(err error) (DesiredResult, error) {
		result.Outcome = verdict.OutcomeFailed
		result.Detail = committedPrefixDetail(0, len(report.Statements), stoppedBeforeVerdict)
		return result, err
	}
	// INV: LK-6 — a run holding a run lock confirms it before the create.
	if err := confirmRunLock(ctx, pool, lock); err != nil {
		return stopBefore(err)
	}
	// INV: ST-2 — the stopped run's row is read before anything is created,
	// so the create never builds a table beside a row that describes
	// another one.
	refused, held, err := refuseCreateOverStoppedRun(ctx, pool, report)
	if err != nil {
		return stopBefore(err)
	}
	if held {
		return refused, nil
	}
	at, err := preflight.CheckTableAbsent(ctx, pool, req.Schema, report.Table)
	if preflight.IsNameOccupied(err) {
		return result.refused(createCollisionRefusal(), fmt.Sprintf(
			"the plan creates %s.%s but the name is already occupied (%v); the live catalog changed "+
				"since the plan was derived — re-derive the plan and review what it says now; nothing was executed",
			report.Schema, report.Table, err)), nil
	}
	if err != nil {
		return stopBefore(fmt.Errorf("verify %s.%s is absent: %w", report.Schema, report.Table, err))
	}
	role, err := preflight.CheckCreatePrivilegesAs(ctx, pool, req.Schema, opts.CreateOwner)
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return result.refused(insufficientPrivilegesRefusal(), privErr.Error()+"; nothing was executed"), nil
	}
	if errors.Is(err, preflight.ErrCreateOwnerNotFound) {
		// The owner is caller configuration and the server has no such
		// role: decidable before anything runs, and the same environmental
		// class as a missing grant — the environment has to change, not the
		// statement. No GRANT can be printed because there is no grantee.
		return result.refused(insufficientPrivilegesRefusal(), fmt.Sprintf(
			"the create owner role %q does not exist on the server; create the role or correct the configured owner; nothing was executed",
			opts.CreateOwner)), nil
	}
	if err != nil {
		return stopBefore(fmt.Errorf("verify creation access in schema %s: %w", report.Schema, err))
	}
	opts.logger().Debug("create preflight passed",
		"schema", at.Schema(), "table", at.Table(), "role", role.Role(), "create_owner", role.Owner())

	rep, execErr := executor.ExecuteCreateAsSteps(ctx, pool, at, role, req.Desired, opts.Budget.Brief, opts.retry(), opts.Progress)
	// The plan's statements and the executor's steps share one order — the
	// CREATE TABLE first, then the indexes in input order — so the verdict
	// at position i is the verdict of Plan.Statements[i].
	for i := range rep.Steps {
		result.Verdicts = append(result.Verdicts, createStepVerdict(report, i, opts))
	}
	if execErr == nil {
		result.Outcome = verdict.OutcomeExecuted
		// The count comes from the committed steps — the same source as
		// the verdicts above — so the disclosure cannot claim more than
		// the executor reported committing.
		result.Detail = fmt.Sprintf("created: all %d planned statements committed", len(rep.Steps))
		return result, nil
	}
	var stepErr *executor.SequenceStepError
	if !errors.As(execErr, &stepErr) {
		// No step error means nothing started: the executor refused the set
		// during admission or its claimed-name catalog preflight.
		if errors.Is(execErr, executor.ErrCreateCollision) {
			return result.refused(createCollisionRefusal(),
				fmt.Sprintf("the create path refused the plan because the catalog already holds a name it claims (%v); "+
					"re-derive the plan against the live catalog to see what holds the name, then drop or rename the occupant, "+
					"name a constraint's index explicitly, or for a sequence use an explicitly named sequence or a non-serial column; nothing was executed", execErr)), nil
		}
		if r, ok := createAdmissionRefusal(execErr); ok {
			return result.refused(r, fmt.Sprintf("the create path refused the plan: %v; nothing was executed", execErr)), nil
		}
		return stopBefore(fmt.Errorf("create %s.%s: %w", report.Schema, report.Table, execErr))
	}
	// FailedStep is the machine-readable discriminator between a sequence
	// that stopped at a step and a run that never started one: a create
	// that fails at step 1 may have left its table standing, and the code
	// says which. The committed prefix is not repeated on this verdict —
	// each earlier step is its own executed verdict above.
	failed := verdict.Verdict{
		Outcome:       verdict.OutcomeFailed,
		Code:          string(executor.OutcomeCode(execErr)),
		Statement:     planStatementSQL(report, stepErr.Step-1),
		Table:         report.Schema + "." + report.Table,
		FailedStep:    stepErr.Step,
		FailedStepSQL: stepErr.SQL,
		Detail:        createFailureDetail(execErr),
	}
	result.Verdicts = append(result.Verdicts, WithServerError(failed, execErr))
	result.Outcome = verdict.OutcomeFailed
	result.Detail = committedPrefixDetail(stepErr.Step-1, len(report.Statements), failedWhat(failed.Code))
	return result, fmt.Errorf("planned statement %d: %w", stepErr.Step, execErr)
}

// failedWhat is the committed-prefix wording for a statement that ended in a
// failed verdict with the given outcome code. A statement whose COMMIT may
// have landed did not demonstrably fail, so the aggregate says its outcome is
// unknown rather than that it failed.
func failedWhat(code string) string {
	if code == string(executor.CodeCommitOutcomeUnknown) {
		return "has an unknown commit outcome — inspect the catalog before retrying"
	}
	return "failed"
}

// createFailureDetail states what the failed create step left behind. A
// bounded attempt that fails rolls back, so nothing remains — except when
// the CREATE TABLE committed and its owned-name verification then failed
// or could not complete: the table stands, and the detail says so rather
// than claiming a rollback. A step whose COMMIT did not return success may
// have landed, so it is reported as unknown, never as rolled back.
func createFailureDetail(err error) string {
	if errors.As(err, new(*executor.CommitOutcomeUnknownError)) {
		return "the step's COMMIT did not return success, so whether it committed cannot be established from the client; " +
			"inspect the catalog for what the step creates before retrying; Code names the outcome"
	}
	if mismatch, ok := errors.AsType[*executor.CreateNameMismatchError](err); ok {
		return fmt.Sprintf("the step's CREATE TABLE committed and was not rolled back: %v; Code names the outcome", mismatch)
	}
	if errors.Is(err, executor.ErrCreateNamesUnverified) {
		return fmt.Sprintf("the step's CREATE TABLE committed and was not rolled back, and whether the table owns every claimed name is unproven: %v; Code names the outcome", err)
	}
	if holderErr, ok := errors.AsType[*executor.LingeringHolderError](err); ok {
		// The step never requested its lock; the detail names the session
		// in the way, as lock_holder does.
		return "the step was not attempted: " + holderErr.Error() + "; it runs unchanged once no transaction holds a conflicting lock on the table; Code names the outcome"
	}
	if waitErr, ok := errors.AsType[*executor.LockWaitError](err); ok {
		// The wait ended on its own error before the step requested its
		// lock, so there is no attempt to have rolled back.
		return notAttemptedDetail(waitErr)
	}
	return "the step's bounded attempt failed and rolled back; Code names the outcome"
}

// createStepVerdict renders one committed create-path step as the executed
// verdict of the plan statement at the same position.
func createStepVerdict(report plan.Report, i int, opts Options) verdict.Verdict {
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: planStatementSQL(report, i),
		Table:     report.Schema + "." + report.Table,
		Detail: fmt.Sprintf("committed within budgets (lock %s, statement %s): the change was effectively instant",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout),
	}
}

// planStatementSQL returns the plan statement at i, empty when the position
// is out of range — a defensive read: the executor's step count equals the
// plan's statement count by construction, and a mismatch must not panic a
// result renderer.
func planStatementSQL(report plan.Report, i int) string {
	if i < 0 || i >= len(report.Statements) {
		return ""
	}
	return report.Statements[i].SQL
}

// AdmitPlan is the all-or-nothing plan-time admission: it refuses the whole
// plan — before anything runs — when the plan cannot converge the table as
// a unit. The checks run from the caller's contract outward: the pinned
// fingerprint first (the caller's approval is void whatever else holds),
// then the destructive guard, then the routed dispositions. An empty
// (already-converged) plan never reaches admission:
// the caller resolves it first, because it carries no plan identity for
// the pin to verify and nothing would run anyway.
//
// A plan holding destructive statements is admitted only when the request
// names the desired table in AllowDestructive; the pin check above has
// already bound that acknowledgement to the reviewed plan. A partitioned
// parent's index drop and a destructive statement that carries no
// definition of what it drops are refused even when the run is
// acknowledged: the first so the operator gets its specific guidance, the
// second so the refusal comes before any statement runs.
func AdmitPlan(req DesiredRequest, report plan.Report) (DesiredResult, bool) {
	refused := DesiredResult{Plan: report}
	if stale, ok := CheckPlanPin(req.ExpectedFingerprint, report); !ok {
		return stale, false
	}
	acknowledged := destructiveAcknowledged(req, report)
	for i, ps := range report.Statements {
		if !ps.Destructive {
			continue
		}
		// INV: RF-6 — a partitioned table's index drop runs only as the
		// reviewed blocking drop the request accepts.
		if isPartitionedIndexDrop(ps) && !acceptsBlockingDrop(req, report, ps) {
			detail := partitionedIndexDropDetail(report, i, ps) + skippedRestDetail(len(report.Statements)-1)
			return refused.refused(destructiveChangeRefusal(), detail), false
		}
		if !acknowledged {
			detail := unacknowledgedDropDetail(req, report, i, ps) + skippedRestDetail(len(report.Statements)-1)
			return refused.refused(destructiveChangeRefusal(), detail), false
		}
		if ps.Drops == nil {
			// The reviewed plan binds a drop to the definition of the
			// object it removes; a destructive statement that carries
			// none cannot be re-checked before it runs, so the plan is
			// refused before any of its statements runs.
			return refused.refused(planIncoherentRefusal(), fmt.Sprintf(
				"planned statement %d (%s) is destructive but carries no definition of what it drops", i+1, ps.SQL)), false
		}
	}
	if refusal, ok := refuseDestructiveWithCopySwap(report); !ok {
		return refusal, false
	}
	if report.Disposition != router.DispositionExecute {
		r, detail, blocked := acceptedPlanRefusal(report, func(ps plan.Statement) bool { return acceptsBlockingDrop(req, report, ps) })
		if blocked {
			return refused.refused(r, detail), false
		}
	}
	return DesiredResult{}, true
}

// unacknowledgedDropDetail names the way through for a destructive statement
// the run did not acknowledge. A run that pinned no fingerprint may come from
// a caller that cannot set one, so it is also given the deliberate path that
// needs no pin: the concurrent idiom for an index, since the imperative front
// door refuses a plain DROP INDEX, and the imperative front door otherwise.
func unacknowledgedDropDetail(req DesiredRequest, report plan.Report, i int, ps plan.Statement) string {
	detail := fmt.Sprintf(
		"planned statement %d discards live structure (%s); desired-state execution runs a destructive "+
			"statement only when the run pins the reviewed plan's fingerprint and names the table in the "+
			"destructive acknowledgement — review the plan, then rerun with ExpectedFingerprint %s and AllowDestructive %s in the request "+
			"(on the command line, --expect-fingerprint %[3]s --allow-destructive %[4]s)",
		i+1, ps.SQL, report.Fingerprint, desiredTable(report))
	if req.ExpectedFingerprint != "" {
		return detail
	}
	if ps.Kind == schemadiff.ChangeDropIndex {
		return detail + ", or drop it deliberately with DROP INDEX CONCURRENTLY, then rerun"
	}
	return detail + ", or run it deliberately through the imperative front door"
}

// isPartitionedIndexDrop reports whether ps drops an index of a partitioned
// table. PostgreSQL has no concurrent drop for one, so the plan refuses the
// statement by design and a reviewed run cannot carry it; its deliberate path
// is the plain drop through the imperative front door.
func isPartitionedIndexDrop(ps plan.Statement) bool {
	return ps.Kind == schemadiff.ChangeDropIndex && ps.Reason == verdict.ReasonUnsupportedPartitionedParent
}

// refuseDestructiveWithCopySwap refuses a plan that both drops something and
// routes a statement through copy-and-swap. Drops run first, and
// copy-and-swap is checked against the table as it was before them, so a
// drop it depends on (the primary key it copies by) would commit and the
// copy-and-swap step would then refuse, leaving the plan half applied. The
// two changes are reviewed and run as separate plans instead.
func refuseDestructiveWithCopySwap(report plan.Report) (DesiredResult, bool) {
	routed, ok := firstCopySwapStatement(report)
	if !ok {
		return DesiredResult{}, true
	}
	for i, ps := range report.Statements {
		if !ps.Destructive {
			continue
		}
		return DesiredResult{Plan: report}.refused(destructiveChangeRefusal(), fmt.Sprintf(
			"planned statement %d discards live structure (%s) and planned statement %d (%s) routes to copy-and-swap; "+
				"the drop would commit before the copy-and-swap step is checked against the changed table, so a plan "+
				"cannot do both: change the desired file to make the drop alone, run that plan, then make the other change%s",
			i+1, ps.SQL, routed+1, report.Statements[routed].SQL, skippedRestDetail(len(report.Statements)-1))), false
	}
	return DesiredResult{}, true
}

// CheckPlanPin is the pin check every desired-state run makes before
// anything else: when expected is set, report must be the plan it pins, or
// it returns the run's refusal and false. An empty plan has no identity to
// verify and always passes. A dry run calls it to report a stale pin as the
// run would.
func CheckPlanPin(expected string, report plan.Report) (DesiredResult, bool) {
	if expected == "" || len(report.Statements) == 0 || expected == report.Fingerprint {
		return DesiredResult{}, true
	}
	if pinsRefusedPreview(expected, report) {
		return DesiredResult{Plan: report}.refused(pinnedRefusedPreviewRefusal(), fmt.Sprintf(
			"the pinned fingerprint %s identifies a dry run's refused preview of this plan, which no run executes; "+
				"pin the plan's own fingerprint, %s",
			expected, report.Fingerprint)), false
	}
	return DesiredResult{Plan: report}.refused(fingerprintMismatchRefusal(), fmt.Sprintf(
		"the plan derived at execution time (fingerprint %s) is not the pinned plan (fingerprint %s); "+
			"the live table or the desired schema changed since the plan was reviewed — re-review the new plan",
		report.Fingerprint, expected)), false
}

// pinsRefusedPreview reports whether expected is the fingerprint a
// desired-state dry run gives its refused preview of report. That preview
// withdraws a plan holding a destructive statement, so its fingerprint
// identifies a plan no run executes, and a pin of it means the operator
// copied the wrong value rather than that the table or the file changed.
func pinsRefusedPreview(expected string, report plan.Report) bool {
	preview := report
	plan.RefuseDestructive(&preview)
	return preview.PinnableFingerprint != "" && expected == preview.Fingerprint
}

// destructiveAcknowledged reports whether the request names the plan's table
// and pins a fingerprint, which AdmitPlan has already checked against report.
func destructiveAcknowledged(req DesiredRequest, report plan.Report) bool {
	return req.AllowDestructive != "" && req.ExpectedFingerprint != "" &&
		req.AllowDestructive == desiredTable(report)
}

// desiredTable is the schema-qualified table the plan converges, spelled the
// way the destructive acknowledgement must name it.
func desiredTable(report plan.Report) string {
	return report.Schema + "." + report.Table
}

// skippedRestDetail names what else a whole-plan destructive refusal
// blocked, so the operator knows the size of what is stopped before
// reading the plan: admission is all-or-nothing, and a desired file
// usually carries several edits at once. Zero skipped statements say
// nothing — there is nothing else in the plan to disclose.
func skippedRestDetail(n int) string {
	switch {
	case n == 1:
		return "; admission is all-or-nothing, so the plan's other statement, even if non-destructive, was not run"
	case n > 1:
		return fmt.Sprintf(
			"; admission is all-or-nothing, so the plan's %d other statements, non-destructive ones included, were not run", n)
	default:
		return ""
	}
}

// planRefusal maps the first non-executable planned statement to the typed
// refusal the aggregate result carries, mirroring how [Run] refuses the
// same dispositions at execution time. A greenfield statement the create
// path refuses by shape carries the create path's own cause in the detail,
// read from the plan's typed field rather than recomputed.
func planRefusal(report plan.Report) (verdict.Refusal, string) {
	r, detail, _ := acceptedPlanRefusal(report, func(plan.Statement) bool { return false })
	return r, detail
}

// acceptedPlanRefusal is planRefusal for a request that accepts some
// refused statements: a statement lifted reports true for is skipped, and
// when every non-executable statement is lifted, blocked is false and the
// plan is admitted.
func acceptedPlanRefusal(report plan.Report, lifted func(plan.Statement) bool) (r verdict.Refusal, detail string, blocked bool) {
	r, detail, blocked = firstPlanRefusal(report, lifted)
	if !blocked && !slices.ContainsFunc(report.Statements, lifted) {
		// The aggregate disposition is non-executable but every statement
		// is: a report this build cannot have produced. Refuse rather than
		// guess.
		return planIncoherentRefusal(),
			fmt.Sprintf("the plan's aggregate disposition is %q but no statement carries it; nothing was executed",
				report.Disposition), true
	}
	return r, detail, blocked
}

// firstPlanRefusal is planRefusal's walk: the refusal of the first
// non-executable statement lifted does not accept, and true, or false when
// there is none. The plan carries the probe-locked retry cause only when
// every such statement does: a retry once the lock is released would meet
// any other refusal again, so a plan with one is refused without the cause.
func firstPlanRefusal(report plan.Report, lifted func(plan.Statement) bool) (verdict.Refusal, string, bool) {
	for i, ps := range report.Statements {
		if ps.Disposition == router.DispositionExecute || lifted(ps) {
			continue
		}
		r, detail := statementRefusal(i, ps)
		if r.Cause() == verdict.CauseAddColumnProbeLocked && laterRefusalOutlastsRetry(report.Statements[i+1:], lifted) {
			return backendUnavailableRefusal(), fmt.Sprintf(
				"planned statement %d (%s) could not be proven to run in place because its probe met another session's lock, and a later statement is refused for a reason that releasing the lock does not clear; nothing was executed",
				i+1, ps.SQL), true
		}
		return r, detail, true
	}
	return verdict.Refusal{}, "", false
}

// laterRefusalOutlastsRetry reports whether any statement not lifted is
// refused for a reason other than a column add's locked probe.
func laterRefusalOutlastsRetry(statements []plan.Statement, lifted func(plan.Statement) bool) bool {
	for i, ps := range statements {
		if ps.Disposition == router.DispositionExecute || lifted(ps) {
			continue
		}
		if r, _ := statementRefusal(i, ps); r.Cause() != verdict.CauseAddColumnProbeLocked {
			return true
		}
	}
	return false
}

// statementRefusal maps one non-executable planned statement, at position
// i, to the typed refusal the aggregate result carries.
func statementRefusal(i int, ps plan.Statement) (verdict.Refusal, string) {
	detail := func(why string) string {
		return fmt.Sprintf("planned statement %d (%s) %s; nothing was executed", i+1, ps.SQL, why)
	}
	switch ps.Disposition {
	case router.DispositionRewriteRequired:
		// A desired-state plan derives a renamed column as a drop and an
		// add and never emits a rename, so the rewrite-required statement
		// here is always one that blocks the table.
		return rewriteRequiredRefusal(), detail("blocks and has no safer native sequence")
	case router.DispositionUnavailable:
		if d, ok := firstUnprovenAddColumn(ps.Decisions); ok {
			return addColumnProbeLockedRefusal(), detail(fmt.Sprintf(
				"could not be proven to run in place: the probe for %s needed a lock another session held; plan the change again once the lock is released",
				d.Operation))
		}
		return backendUnavailableRefusal(), detail("routes to an execution strategy that does not carry this operation yet")
	case router.DispositionRefuse:
		// The plan-side registry classified the statement when it was
		// refused; the class travels with the statement. A refused
		// statement the plan could not classify is a report this build
		// cannot have produced.
		if ps.Cause != "" {
			if r, ok := plan.CreateShapeRefusal(ps.Cause); ok {
				return r, detail("is refused by the create path: " + ps.Cause.Description())
			}
			return planIncoherentRefusal(), detail(fmt.Sprintf("is refused by the create path with a cause this build does not classify (%q)", ps.Cause))
		}
		r, err := verdict.NewRefusal(ps.Class, ps.Reason, ps.Owner)
		if err == nil && r.Reason() == verdict.ReasonDeclarativeForeignKey {
			return r.WithCause(ps.RefusalCause), detail(foreignKeyDropRefusalDetail(ps.RefusalCause))
		}
		if err == nil && r.Reason() == verdict.ReasonForeignKeyRefused {
			return r, detail(foreignKeyRefusedDetail)
		}
		if err == nil {
			if d, ok := firstRefusedDecision(ps.Decisions); ok {
				if why, specific := refusedDecisionDetail(d); specific {
					return r, detail("has no safe path: " + why)
				}
			}
			return r, detail("has no safe path")
		}
		// Keep the statement's own reason where it has one; the class
		// says the build produced a refusal it did not classify.
		if unclassified, err := verdict.NewRefusal(verdict.ClassInvariantViolation, ps.Reason, ""); err == nil {
			return unclassified, detail("is refused but carries no refusal class")
		}
		return planIncoherentRefusal(), detail("is refused but carries no refusal class")
	default:
		return planIncoherentRefusal(), detail("carries a disposition this build does not know")
	}
}

// foreignKeyRefusedDetail says why desired-state apply does not run a
// statement that adds a foreign key in a run asked to refuse them, and what
// to do instead. pg-sprite would run the statement otherwise, so the detail
// names the project's rule rather than a missing safe path.
const foreignKeyRefusedDetail = "adds a foreign key, and this run refuses foreign keys. Remove the foreign key from the desired file"

// foreignKeyDropRefusalDetail says why desired-state apply does not run a
// planned foreign-key drop, and what to do instead, by the kind of drop
// the plan refused.
func foreignKeyDropRefusalDetail(cause verdict.Cause) string {
	switch cause {
	case verdict.CauseChangedForeignKey:
		return "drops a foreign key the file changes under the same name on a partitioned table, where the new key cannot be added in the same statement, " +
			"which would leave writes checked against no key until the new one is added — declare the changed key under a new name"
	case verdict.CauseColumnFirstForeignKey:
		return "drops a foreign key ahead of the key the plan adds or validates, because the plan also changes a column and runs its drops first, " +
			"which would leave writes checked against no key until the new one is added — apply the column change on its own first, then the foreign key change"
	case verdict.CauseUndeclarableForeignKey:
		return "drops a foreign key a desired file cannot declare, one into another schema or one onto its own table through a standalone unique index — " +
			"to remove it, run the statement through the imperative front door (migrate --alter)"
	default:
		return "drops a foreign key: either the file changes it under the same name on a partitioned table, so declare the changed key under a new name, " +
			"or the plan also changes a column and runs its drops first, so apply the column change on its own first, " +
			"or a desired file cannot declare it, so remove it through the imperative front door (migrate --alter)"
	}
}

// refusedAtExecution folds the refused verdict v of planned statement i of
// n into the aggregate result: the statement's classified refusal and, for
// a shape refusal, its list of every shape cause, so a host reads causes
// from the result wherever the refusal surfaced.
func (r DesiredResult) refusedAtExecution(v verdict.Verdict, i, n int) (DesiredResult, error) {
	// INV: RF-7 — the aggregate carries the statement verdict's
	// classified refusal; a refused verdict Run produced without a valid
	// class is a breach of the engine's own contract.
	ref, err := v.Refusal()
	if err != nil {
		r.Outcome = verdict.OutcomeFailed
		r.Detail = committedPrefixDetail(i, n, "was refused at execution time")
		return r, fmt.Errorf("%w: planned statement %d refused without a classified refusal: %w",
			executor.ErrInvariantViolation, i+1, err)
	}
	r.Causes = v.Causes
	r.PartitionedIndexes = v.PartitionedIndexes
	return r.refused(ref, committedPrefixDetail(i, n, "was refused at execution time")), nil
}

// committedPrefixDetail states how far convergence got when execution
// stopped at statement i (0-based) of n: the statements before it are
// committed and stay committed. A stop on the first statement says plainly
// that nothing committed before it — it does not claim the table is
// untouched, because a failed statement's own committed steps are
// disclosed by that statement's verdict, not here.
func committedPrefixDetail(i, n int, what string) string {
	if i == 0 {
		return fmt.Sprintf("planned statement 1 of %d %s; nothing was committed before it", n, what)
	}
	return fmt.Sprintf("planned statement %d of %d %s; the %d preceding statements committed and remain in effect",
		i+1, n, what, i)
}

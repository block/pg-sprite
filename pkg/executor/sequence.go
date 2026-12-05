// This file is the native sequence executor: it runs a planner-produced
// safer native sequence under the autocommit-each-step contract
// (planner.ExecutionAutocommit) — one statement at a time, in order, each
// in its own implicit or bounded transaction, never inside one enclosing
// block. It is what executes the Phase 3 idioms whose safety comes from
// their sequencing: NOT VALID plus an online VALIDATE, ADD PRIMARY KEY /
// UNIQUE USING INDEX over a concurrent build, the four-step SET NOT NULL,
// and the single-step fast-default and metadata-only changes.
//
// The executor never trusts the caller's classification (see SAFETY.md):
// every step is re-parsed by the real grammar and admitted by shape before
// anything executes, and every step runs bounded — brief catalog steps
// under the optimistic attempt's budgets, the constraint-validation scan
// under its own generous budget, and concurrent index builds under the
// dedicated CONCURRENTLY executor. A step that turns out to do rewrite
// work is cancelled cleanly by its budget, exactly like a blind optimistic
// attempt.
//
// A failed step ends the run immediately: the steps before it committed
// and their partial state remains, by design — each planner sequence
// constructor documents what a failed step leaves behind and how a retry
// resumes. The typed *SequenceStepError names the failed step so an
// operator or orchestrator can apply that contract.

package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// Typed admission refusals for the sequence executor. Admission covers the
// whole sequence before the first step executes, so a sequence that cannot
// be finished is never started.
var (
	// ErrEmptySequence is returned for a sequence with no steps: reporting
	// success over nothing executed would be a false proof.
	ErrEmptySequence = errors.New("sequence has no steps")
	// ErrUnsupportedSequenceStep is returned when a step is not one of the
	// shapes this executor can run safely: an ALTER TABLE step, a lone
	// DETACH PARTITION ... CONCURRENTLY, or a CREATE INDEX CONCURRENTLY
	// step. The concurrent forms of other statements are refused
	// deliberately — a DROP INDEX CONCURRENTLY or REINDEX CONCURRENTLY is
	// not driven yet.
	ErrUnsupportedSequenceStep = errors.New("step is not a shape the sequence executor can run safely")
	// ErrUnsupportedPartitionedParent is returned when the target is a
	// partitioned parent and the admitted sequence is not supported there.
	ErrUnsupportedPartitionedParent = errors.New("sequence is not supported on a partitioned parent")
)

// StepKind is the typed execution class a step was admitted under;
// automation branches on it, never on the step's SQL text.
type StepKind string

// The execution classes a step can be admitted under.
const (
	// StepBrief: a bounded transactional run under the brief budgets — a
	// catalog change that must prove itself effectively instant, exactly
	// like an optimistic attempt.
	StepBrief StepKind = "brief"
	// StepConcurrentIndexBuild: a CREATE INDEX CONCURRENTLY delegated to
	// the dedicated concurrent build executor, with its wait policy and
	// invalid-index verdict.
	StepConcurrentIndexBuild StepKind = "concurrent-index-build"
	// StepValidateConstraint: an ALTER TABLE ... VALIDATE CONSTRAINT, alone
	// or beside operations that also take only SHARE UPDATE EXCLUSIVE — a
	// long online scan, bounded by the validate budget rather than the
	// brief one.
	StepValidateConstraint StepKind = "validate-constraint"
	// StepDetachPartition: an ALTER TABLE whose one subcommand is DETACH
	// PARTITION ... CONCURRENTLY, run outside a transaction block under
	// the brief budgets, which finishes a partition an earlier run left
	// detach-pending.
	StepDetachPartition StepKind = "detach-partition-concurrently"
)

// StepKinds returns the closed set of StepKind values. It is part of the
// documented contract: docs/execution-model.md names every kind.
func StepKinds() []StepKind {
	return []StepKind{StepBrief, StepConcurrentIndexBuild, StepValidateConstraint, StepDetachPartition}
}

// ValidateBudget bounds one VALIDATE CONSTRAINT step. The validation scan
// is long by design — it is the online half of the NOT VALID pattern — so
// it gets its own overall bound instead of the brief statement budget,
// while lock acquisition stays tightly bounded: the SHARE UPDATE EXCLUSIVE
// it takes conflicts with other DDL, and queueing behind one must not
// stall the sequence for the whole scan budget.
type ValidateBudget struct {
	// LockTimeout bounds how long the step may wait in the lock queue.
	LockTimeout time.Duration
	// Overall bounds the whole validation scan via statement_timeout;
	// expect large tables to need a generous value.
	Overall time.Duration
}

// validate rejects budgets that would leave the validation unbounded.
func (b ValidateBudget) validate() error {
	// INV: LK-2 — the validation is bounded by construction; below one
	// millisecond a setting truncates to zero, which disables the
	// corresponding PostgreSQL limit entirely.
	if b.LockTimeout < minBudget {
		return fmt.Errorf("validate lock budget must be at least %s, got %s", minBudget, b.LockTimeout)
	}
	if b.LockTimeout > maxOverallBudget {
		return fmt.Errorf("validate lock budget must be at most %s, got %s", maxOverallBudget, b.LockTimeout)
	}
	if b.Overall < minBudget {
		return fmt.Errorf("validate overall budget must be at least %s, got %s", minBudget, b.Overall)
	}
	if b.Overall > maxOverallBudget {
		return fmt.Errorf("validate overall budget must be at most %s, got %s", maxOverallBudget, b.Overall)
	}
	return nil
}

// SequenceBudget bounds one sequence run: each admitted step class carries
// its own budget, because the classes have opposite needs — a brief
// catalog step must be cancelled fast, a validation scan and a concurrent
// build must be allowed to run long.
type SequenceBudget struct {
	// Brief bounds every brief catalog step.
	Brief Budget
	// Concurrent bounds every concurrent index build step.
	Concurrent ConcurrentBudget
	// Validate bounds every VALIDATE CONSTRAINT step.
	Validate ValidateBudget
}

// validate rejects budget sets with any unbounded member. All three are
// validated regardless of which step classes the sequence contains: a
// budget set is a unit, and admitting a partially-invalid one would make
// the same SequenceBudget pass or fail depending on the SQL next to it.
func (b SequenceBudget) validate() error {
	if err := b.Brief.validate(); err != nil {
		return err
	}
	if err := b.Concurrent.validate(); err != nil {
		return err
	}
	return b.Validate.validate()
}

// StepReport says what one committed step did, machine-readably.
type StepReport struct {
	// SQL is the step's statement as submitted.
	SQL string `json:"sql"`
	// Kind is the execution class the step ran under.
	Kind StepKind `json:"kind"`
	// Duration is the wall-clock time of the step, session setup and
	// verification included. It encodes as integer nanoseconds.
	Duration time.Duration `json:"duration_ns"`
	// Index carries the concurrent build's verified report; nil for every
	// other step kind.
	Index *IndexBuildReport `json:"index,omitempty"`
	// FinishedPendingDetach is true for a detach step that found its
	// partition left detach-pending by an earlier run and finished it with
	// DETACH PARTITION ... FINALIZE.
	FinishedPendingDetach bool `json:"finished_pending_detach,omitempty"`
	// AlreadyDetached is true for a detach step that found its partition
	// already a table of its own with the table's columns, detached by an
	// earlier run or by a detach the server finished after its client went
	// away, and ran nothing.
	AlreadyDetached bool `json:"already_detached,omitempty"`
}

// SequenceReport is the record of a sequence run: one report per committed
// step, in execution order. On success it covers every step; alongside a
// *SequenceStepError it covers exactly the committed prefix, so a caller
// can disclose what already happened.
type SequenceReport struct {
	// Steps are the per-step reports, in execution order.
	Steps []StepReport `json:"steps"`
}

// SequenceStepError reports that a step failed and the run stopped there.
// The steps before it committed and their partial state remains — the
// planner's sequence constructors document what each failed step leaves
// behind and how a retry resumes. Err carries the step's own typed failure
// (*BudgetError, *InvalidIndexError, a server error) for errors.Is/As.
type SequenceStepError struct {
	// Step is the failed step's 1-based position, matching the numbering
	// the planner's partial-failure contracts use.
	Step int
	// Total is the number of steps the sequence was admitted with.
	Total int
	// Kind is the execution class the failed step ran under.
	Kind StepKind
	// SQL is the failed step's statement.
	SQL string
	// Err is the step's underlying failure.
	Err error
}

// Error implements the error interface. It names the failed step and the
// committed prefix, because "what already happened" is the first triage
// question a partial sequence raises.
func (e *SequenceStepError) Error() string {
	if e.Step == 1 {
		return fmt.Sprintf("sequence step 1 of %d (%s) failed; no earlier steps had committed: %v",
			e.Total, e.Kind, e.Err)
	}
	return fmt.Sprintf("sequence step %d of %d (%s) failed; steps before it committed and their state remains: %v",
		e.Step, e.Total, e.Kind, e.Err)
}

// Unwrap exposes the step's failure to errors.Is/As.
func (e *SequenceStepError) Unwrap() error { return e.Err }

// sequenceStep is one admitted step: its statement, re-parsed by the real
// grammar, and the execution class admission proved for it.
type sequenceStep struct {
	st   statement.Statement
	kind StepKind
}

// RunSequence runs steps in order against the preflighted table, each step
// in its own implicit or bounded transaction — the autocommit-each-step
// contract a planner-produced safer sequence carries. The pool must come
// from pkg/dbconn and, when the sequence contains a concurrent index build,
// must allow at least two connections (see BuildIndexConcurrently). The
// whole sequence is admitted before the first step executes: every step is
// re-parsed, its shape classified, and its target verified against the
// preflight proof, so a sequence this executor cannot finish is never
// started. On success every step committed and the report says what each
// did. On failure the run stops at the failing step and returns a typed
// *SequenceStepError; the committed prefix remains, per the planner's
// documented partial-failure contracts, and the returned report covers
// exactly that prefix.
//
// Like the concurrent build — and unlike a blind optimistic attempt — no
// size-guard proof is required beyond the preflight itself: long scans on
// large tables are the sequence pattern's purpose, and every brief step is
// still individually bounded by the brief budgets. retry bounds
// lock_timeout retries on each owner-gated step, exactly as in
// ExecuteNative.
func RunSequence(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy) (SequenceReport, error) {
	return runSequence(ctx, pool, pt, steps, b, retry, nil, nil, nil, nil, 0)
}

// RunSequenceAdopting is RunSequence for a planned ADD CONSTRAINT ... USING
// INDEX: the step that takes over adopts.Index first checks, under the
// table's lock and in the same transaction, that the index is still valid
// and still has adopts.Def, and refuses with ErrAdoptedIndexDrift when it
// is not. A sequence with no step that takes over that index is refused as
// an invariant violation before anything runs.
func RunSequenceAdopting(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy, adopts schemadiff.IndexAdoption) (SequenceReport, error) {
	return runSequence(ctx, pool, pt, steps, b, retry, &adopts, nil, nil, nil, 0)
}

// RunSequenceDropping is RunSequence for a planned drop of a column,
// constraint, or NOT NULL: the step that drops dropped first checks, under
// the table's lock, that it still has the definition the plan carried, and
// refuses with ErrDroppedObjectDrift, dropping nothing, when it does not. A
// sequence with no step that drops it is refused as an invariant violation
// before anything runs.
func RunSequenceDropping(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy, dropped schemadiff.DroppedObject) (SequenceReport, error) {
	return runSequence(ctx, pool, pt, steps, b, retry, nil, nil, &dropped, nil, 0)
}

// RunSequenceValidating is RunSequence for a planned VALIDATE CONSTRAINT:
// the step that validates validates.Constraint first checks, under the
// table's lock and in the same transaction, that the constraint still has
// validates.Def, and refuses with ErrValidatedConstraintDrift when it does
// not. A sequence with no step that validates that constraint is refused
// as an invariant violation before anything runs.
func RunSequenceValidating(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy, validates schemadiff.ConstraintValidation) (SequenceReport, error) {
	return runSequence(ctx, pool, pt, steps, b, retry, nil, &validates, nil, nil, 0)
}

// RunSequenceWithProgress runs a sequence while updating tracker with the
// current step and its execution class. The caller may poll concurrently.
func RunSequenceWithProgress(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy, tracker *progress.Tracker) (rep SequenceReport, err error) {
	if tracker == nil {
		return rep, fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	tracker.Start(len(steps), progress.OperationAdmitting)
	defer func() { tracker.Finish(err) }()
	return runSequence(ctx, pool, pt, steps, b, retry, nil, nil, nil, tracker, 0)
}

// elapsedSince reports the time since start on the tracker's injected clock
// when one is present, falling back to the wall clock. Both the step report
// and the typed budget corroboration must read the same clock that produced
// start, or an injected test clock would skew the elapsed value.
func elapsedSince(tracker *progress.Tracker, start time.Time) time.Duration {
	if tracker != nil {
		return tracker.Now().Sub(start)
	}
	return time.Since(start)
}

// runSequence runs the admitted steps, reporting each to tracker when one
// is set: as its own position in the sequence when runStep is zero, or as
// runStep, the step of a longer run the whole sequence is (RunStep).
func runSequence(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, steps []string, b SequenceBudget, retry RetryPolicy, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject, tracker *progress.Tracker, runStep int) (SequenceReport, error) {
	var rep SequenceReport
	if err := b.validate(); err != nil {
		return rep, err
	}
	// A defective retry policy is decidable at admission; ExecuteNative
	// would refuse it anyway, but discovering that mid-run would leave a
	// committed prefix behind a refusal this executor could have made up
	// front.
	if err := retry.validate(); err != nil {
		return rep, err
	}
	// INV: ST-6 — every step's shape and target is admitted before the first
	// step runs, so a refusal decided from a step's shape leaves nothing
	// committed.
	admitted, err := admitSequence(pt.Schema(), pt.Table(), steps)
	if err != nil {
		return rep, err
	}
	partitioned, serverMajor, err := sequenceTargetFacts(ctx, pool, pt.Schema(), pt.Table())
	if err != nil {
		return rep, err
	}
	if partitioned {
		cause, checkErr := preflight.RefusesPartitionedParent(serverMajor, steps)
		if checkErr != nil {
			return rep, checkErr
		}
		if cause != "" {
			return rep, fmt.Errorf("%s: %w", cause, ErrUnsupportedPartitionedParent)
		}
	}
	// INV: LK-2 — the concurrent executor's pool guard is re-proven for
	// the whole sequence before the first step executes: a too-small pool
	// is decidable now, and letting BuildIndexConcurrently discover it
	// mid-run would leave a committed prefix behind a refusal this
	// executor could have made up front.
	if sequenceHasConcurrentBuild(admitted) && pool.Config().MaxConns < 2 {
		return rep, ErrPoolTooSmall
	}
	// A concurrent detach the table's DEFAULT partition rules out is
	// decidable now, before any step commits.
	for _, step := range admitted {
		if step.kind != StepDetachPartition {
			continue
		}
		if err := AdmitDetachPartition(ctx, pool, step.st.SQL()); err != nil {
			return rep, err
		}
	}
	adoptingStep, err := adoptionStep(admitted, adopts)
	if err != nil {
		return rep, err
	}
	validatingStep, err := validationStep(admitted, validates)
	if err != nil {
		return rep, err
	}
	droppedStep, err := droppingStep(admitted, dropped)
	if err != nil {
		return rep, err
	}
	for i, step := range admitted {
		start := time.Now()
		if tracker != nil {
			reported := i + 1
			if runStep > 0 {
				reported = runStep
			}
			tracker.StartStep(reported, progressOperation(step.kind), step.st.SQL())
			start = tracker.Now()
		}
		var indexReport *IndexBuildReport
		detach := detachRan
		switch step.kind {
		case StepDetachPartition:
			detach, err = detachPartitionConcurrently(ctx, pool, pt, step.st, b.Brief, retry)
		case StepConcurrentIndexBuild:
			r, buildErr := buildIndexConcurrently(ctx, pool, step.st.SQL(), b.Concurrent, tracker)
			err = buildErr
			if buildErr == nil {
				indexReport = &r
			}
		case StepValidateConstraint:
			var stepValidates *schemadiff.ConstraintValidation
			if i == validatingStep {
				stepValidates = validates
			}
			err = executeNative(ctx, pool, pt, step.st, Budget{
				LockTimeout:      b.Validate.LockTimeout,
				StatementTimeout: b.Validate.Overall,
			}, retry, nil, stepValidates, nil, tracker)
			err = corroborateValidateCancel(ctx, err, b.Validate, elapsedSince(tracker, start))
		case StepBrief:
			var stepAdopts *schemadiff.IndexAdoption
			if i == adoptingStep {
				stepAdopts = adopts
			}
			var stepDropped *schemadiff.DroppedObject
			if i == droppedStep {
				stepDropped = dropped
			}
			err = executeNative(ctx, pool, pt, step.st, b.Brief, retry, stepAdopts, nil, stepDropped, tracker)
		default:
			// Admission produces only the four kinds above; an unknown
			// kind here is a programming error and aborts fail-closed.
			err = fmt.Errorf("%w: unhandled step kind %q", ErrInvariantViolation, step.kind)
		}
		if err != nil {
			return rep, &SequenceStepError{Step: i + 1, Total: len(admitted), Kind: step.kind, SQL: step.st.SQL(), Err: err}
		}
		duration := elapsedSince(tracker, start)
		rep.Steps = append(rep.Steps, StepReport{
			SQL:                   step.st.SQL(),
			Kind:                  step.kind,
			Duration:              duration,
			Index:                 indexReport,
			FinishedPendingDetach: detach == detachFinishedPending,
			AlreadyDetached:       detach == detachFoundDetached,
		})
	}
	return rep, nil
}

// sequenceTargetFacts re-verifies the relation kind and server version at
// executor admission rather than trusting a caller's earlier classification.
func sequenceTargetFacts(ctx context.Context, pool *pgxpool.Pool, schema, table string) (bool, int, error) {
	facts, err := preflight.LookupTargetFacts(ctx, pool, schema, table)
	if errors.Is(err, preflight.ErrTableNotFound) {
		return false, 0, fmt.Errorf("admit sequence target %s: %w", qualifiedName(schema, table), ErrTableNotFound)
	}
	if err != nil {
		return false, 0, fmt.Errorf("admit sequence target %s: %w", qualifiedName(schema, table), err)
	}
	return facts.Partitioned(), facts.ServerMajor(), nil
}

func progressOperation(kind StepKind) progress.Operation {
	switch kind {
	case StepBrief, StepDetachPartition:
		// A concurrent detach does no work the server reports: it runs
		// under the brief budgets, waiting on locks and older snapshots.
		return progress.OperationBrief
	case StepValidateConstraint:
		return progress.OperationValidate
	case StepConcurrentIndexBuild:
		return progress.OperationConcurrentIndex
	default:
		return ""
	}
}

// sequenceHasConcurrentBuild reports whether any admitted step is a
// concurrent index build — the class whose executor needs the two-connection
// pool guarantee.
func sequenceHasConcurrentBuild(steps []sequenceStep) bool {
	for _, s := range steps {
		if s.kind == StepConcurrentIndexBuild {
			return true
		}
	}
	return false
}

// corroborateValidateCancel disambiguates a statement-cancellation verdict
// on a validate step, with the same three-way typing as the concurrent
// build executor. SQLSTATE 57014 is query_canceled generally — an
// operator's pg_cancel_backend and the caller's own context raise the same
// code as statement_timeout — and the brief mapping reads all of them as
// statement-budget exhaustion. That conflation is tolerable inside a
// seconds-scale brief budget, but wrong across the validate class's
// generous budget: a deliberate cancel hours early would read as
// exhaustion, and exhaustion invites escalation to a heavier strategy when
// the cancel means the change should be left alone. Elapsed time
// corroborates the budget: its statement_timeout cannot fire before the
// budget elapses, so a cancellation at or past it is the budget's own.
// Below the budget, an ended caller context makes the cancellation the
// caller's (ErrCancelledByCaller) — whether the server's 57014 or the
// client's own context error reached the executor first — and a live one
// makes a 57014 external. The original verdict is folded into the
// message, not the chain — the whole point is that neither failure is a
// *BudgetError.
func corroborateValidateCancel(ctx context.Context, err error, b ValidateBudget, elapsed time.Duration) error {
	// INV: LK-4 — a COMMIT that ended with the caller's context may have
	// landed, so it stays an unknown outcome rather than a cancellation the
	// client can call clean.
	if _, ok := errors.AsType[*CommitOutcomeUnknownError](err); ok {
		return err
	}
	var budgetErr *BudgetError
	serverCancelled := errors.As(err, &budgetErr) && budgetErr.Cause == CauseStatement
	if serverCancelled && elapsed >= b.Overall {
		return err
	}
	clientCancelled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if ctxErr := ctx.Err(); ctxErr != nil && (serverCancelled || clientCancelled) {
		return fmt.Errorf("%w (after %s of a %s budget, %w): %s",
			ErrCancelledByCaller, elapsed.Round(time.Millisecond), b.Overall, ctxErr, err.Error())
	}
	if serverCancelled {
		return fmt.Errorf("%w (after %s of a %s budget): %s",
			ErrCancelledExternally, elapsed.Round(time.Millisecond), b.Overall, err.Error())
	}
	return err
}

// admitSequence re-parses and classifies every step and verifies each
// targets the preflighted table, before anything executes. A refusal names
// the offending step by 1-based position.
func admitSequence(schema, table string, steps []string) ([]sequenceStep, error) {
	return admitSteps(steps, func(sql string) (sequenceStep, error) {
		return admitStep(schema, table, sql)
	})
}

// AdmitSequenceShape runs the statement-shape half of the sequence
// executor's admission over steps — every step re-parsed and classified —
// without the preflight-dependent target check, so a caller holding no
// preflight proof (a dry run) learns the shape refusals RunSequence would
// return before it executes anything. The refusals and their step-position
// wrapping are exactly those of RunSequence's admission. Every step must be
// schema-qualified: a concurrent index build is refused otherwise, because
// the executor proves its target by schema.
func AdmitSequenceShape(steps []string) error {
	_, err := admitSteps(steps, admitStepShape)
	return err
}

// admitSteps applies admit to every step in order, stopping at the first
// refusal, which it names by 1-based position.
func admitSteps(steps []string, admit func(sql string) (sequenceStep, error)) ([]sequenceStep, error) {
	if len(steps) == 0 {
		return nil, ErrEmptySequence
	}
	admitted := make([]sequenceStep, 0, len(steps))
	for i, sql := range steps {
		step, err := admit(sql)
		if err != nil {
			return nil, fmt.Errorf("sequence step %d of %d: %w", i+1, len(steps), err)
		}
		admitted = append(admitted, step)
	}
	return admitted, nil
}

// admitStep classifies one step by its parsed shape, then verifies its
// target. Shape comes before the target check so an unsupported statement
// is reported as the shape refusal it is, not as a target mismatch (see
// admitStepShape for the admissible shapes).
func admitStep(schema, table, sql string) (sequenceStep, error) {
	step, err := admitStepShape(sql)
	if err != nil {
		return sequenceStep{}, err
	}
	st := step.st
	// INV: ST-7 — every step runs only against the table the preflight
	// proof verified; checked here for the whole sequence so a mixed-target
	// sequence is refused before its first step executes, and re-checked by
	// the brief runner per statement.
	if st.Table() == "" || st.Schema() != schema || st.Table() != table {
		return sequenceStep{}, fmt.Errorf("%w: ST-7: step targets %q but preflight verified %q",
			ErrInvariantViolation, qualifiedName(st.Schema(), st.Table()), qualifiedName(schema, table))
	}
	return step, nil
}

// admitStepShape classifies one step by its parsed shape. Only two statement
// kinds are admissible: a CREATE INDEX CONCURRENTLY (delegated to the
// concurrent build executor) and an ALTER TABLE, split into the long-running
// VALIDATE CONSTRAINT class and the brief class everything else runs under.
// Anything else — including every other CONCURRENTLY form — is refused typed.
func admitStepShape(sql string) (sequenceStep, error) {
	st, err := statement.ParseOne(sql)
	if err != nil {
		return sequenceStep{}, err
	}
	switch st.Kind() {
	case statement.KindCreateIndex:
		if !st.Concurrent() {
			// A blocking CREATE INDEX never belongs in a safer sequence;
			// the planner emits only the concurrent form.
			return sequenceStep{}, fmt.Errorf("blocking CREATE INDEX: %w", ErrUnsupportedSequenceStep)
		}
		// The delegated executor's statically-decidable admission
		// requirements — a named index, no IF NOT EXISTS, a
		// schema-qualified table — are proven here too: a refusal
		// decidable before anything executes must never fire mid-run
		// after earlier steps committed.
		if _, err := admitConcurrentIndexBuild(sql); err != nil {
			return sequenceStep{}, err
		}
		return sequenceStep{st: st, kind: StepConcurrentIndexBuild}, nil
	case statement.KindAlterTable:
		return admitAlterTableStep(st, sql)
	default:
		return sequenceStep{}, fmt.Errorf("statement kind %q: %w", st.Kind(), ErrUnsupportedSequenceStep)
	}
}

// admitAlterTableStep splits ALTER TABLE steps into their execution
// classes. A VALIDATE CONSTRAINT — and only a lone one — gets the validate
// class: in a multi-operation ALTER the validation shares its transaction
// with the other subcommands, so the whole statement must prove itself
// under the brief budgets instead. A lone DETACH PARTITION ... CONCURRENTLY
// gets the detach class; any other CONCURRENTLY subcommand is refused. A
// DETACH PARTITION ... FINALIZE is refused too, by its shape and whatever
// the partition's state: it finishes a pending detach only as the detach
// step runs it, after reading that state, so a step that carries it is
// pointed at the concurrent detach that finishes it rather than run as a
// brief step.
func admitAlterTableStep(st statement.Statement, sql string) (sequenceStep, error) {
	if st.FinalizesDetach() {
		return sequenceStep{}, fmt.Errorf("pg-sprite does not run DETACH PARTITION ... FINALIZE as written; running the "+
			"DETACH PARTITION ... CONCURRENTLY statement that started the detach again finishes it, "+
			"or run this statement directly against the database: %w", ErrUnsupportedSequenceStep)
	}
	detaches, err := isConcurrentDetach(st)
	if err != nil {
		return sequenceStep{}, err
	}
	if detaches {
		return sequenceStep{st: st, kind: StepDetachPartition}, nil
	}
	ops, err := statement.ParseOps(sql)
	if err != nil {
		return sequenceStep{}, err
	}
	for _, op := range ops {
		if op.Concurrent {
			return sequenceStep{}, fmt.Errorf("%s: %w", op.Describe(), ErrUnsupportedSequenceStep)
		}
	}
	if validatesOnline(ops) {
		return sequenceStep{st: st, kind: StepValidateConstraint}, nil
	}
	return sequenceStep{st: st, kind: StepBrief}, nil
}

// validatesOnline reports whether ops validate a constraint and take no
// lock stronger than SHARE UPDATE EXCLUSIVE, so the validation scan runs
// with reads and writes flowing and earns the validate budget rather than
// the brief one.
func validatesOnline(ops []statement.Op) bool {
	validates := false
	for _, op := range ops {
		if !op.TakesShareUpdateExclusiveOnly() {
			return false
		}
		validates = validates || op.Kind == statement.OpValidateConstraint
	}
	return validates
}

// adoptionStep returns the index of the admitted step that takes over
// adopts.Index, or -1 when adopts is nil. A planned adoption no step
// performs, or one a step other than a brief native attempt performs, is a
// breach of the plan's own contract and refuses before anything runs.
func adoptionStep(admitted []sequenceStep, adopts *schemadiff.IndexAdoption) (int, error) {
	if adopts == nil {
		return -1, nil
	}
	for i, step := range admitted {
		ok, err := adoptsIndex(step.st, adopts.Index)
		if err != nil {
			return -1, err
		}
		if !ok {
			continue
		}
		if step.kind != StepBrief {
			return -1, fmt.Errorf("%w: step %d takes over index %s as a %s step, not a brief one",
				ErrInvariantViolation, i+1, adopts.Index, step.kind)
		}
		return i, nil
	}
	return -1, fmt.Errorf("%w: no step takes over index %s, which the plan adopts", ErrInvariantViolation, adopts.Index)
}

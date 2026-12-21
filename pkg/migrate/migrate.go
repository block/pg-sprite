// Package migrate is the imperative front door as a library: one parsed
// statement in — gate, resolve, introspect, classify, route, execute — and
// exactly one verdict out. The CLI's migrate command and orchestrators
// embedding pg-sprite share this one pipeline, so a verdict means the same
// thing no matter which caller produced it.
//
// [RunDesired] is the declarative execution loop on the same pipeline: one
// parsed desired-state schema in, the convergence plan derived through
// diffplan.Plan, and every planned statement executed back through [Run] —
// per-statement verdicts, committed-prefix semantics, stop at the first
// refusal or failure. Both entry points share [Options], the executors,
// and the verdict contract; the desired loop adds only plan admission and
// sequencing.
//
// Callers own the boundary concerns: parse the statement through
// [statement.ParseOne] (or the desired schema through
// [statement.ParseDesired]; a parse failure surfaces at the caller) and
// build the connection through [dbconn.NewPool]. [Gate] is exported so a
// caller can refuse an unsupported statement kind before dialing; [Run]
// re-checks it, so a caller that skips the early gate still cannot execute
// a gated kind.
//
// [Run] takes the concrete [pgxpool.Pool] that [dbconn.NewPool] returns —
// a deliberate concrete dependency, not an oversight: the execution paths
// need the full pool surface (dedicated sessions for concurrent builds,
// per-step transactions), a narrower interface would admit handles those
// paths cannot use, and it is the same handle the declarative front door
// (diffplan.Plan) takes, so the two front doors embed identically.
//
// Before a v1 module tag the Go API carries no compatibility promise: the
// JSON [verdict.Verdict] is the stability boundary, the Go API follows at
// v1 (see docs/architecture.md).
package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Options carries the execution policy for one [Run]: the safety budgets,
// the retry policy, the size guard, and the operator's force
// acknowledgement. The zero value is not a runnable policy: callers set the
// budgets and the size guard deliberately — [DefaultOptions] is the
// sanctioned starting point (the same policy the CLI's flag defaults
// wire), an embedding orchestrator tunes from there.
type Options struct {
	// CreateOwner is the role greenfield tables are created as. Empty means
	// create as the connected role.
	CreateOwner string

	// Force is the typed acknowledgement to run the submitted form as-is,
	// overriding a safer-sequence substitution or a rewrite-required /
	// backend-unavailable refusal. It must name the resolved
	// schema-qualified target table exactly; empty means the engine's
	// routing decides. A value naming any other table returns
	// [ErrForceMismatch], an [AcknowledgementMismatchError]. Planner refusals (no known safe path) and gated
	// statement kinds cannot be forced.
	Force string

	// AcceptBlocking is the typed acknowledgement to run one eligible
	// refused statement as-is, without online safety, under the engine-owned
	// lock and statement budgets in Budget.Brief: today a plain
	// single-relation DROP INDEX, REINDEX INDEX, or REINDEX TABLE the
	// statement-kind gate refuses. It must name the schema-qualified table
	// whose lock the operator accepts — the index's owning table, resolved
	// from the catalog — exactly; empty means every refusal stands. A
	// value naming any other table returns [ErrAcceptBlockingMismatch], an [AcknowledgementMismatchError].
	// Ineligible refusals stand regardless. Force and AcceptBlocking are
	// mutually exclusive: a statement reaches one routing decision, and
	// one acknowledgement names it. An accepted DROP INDEX also needs
	// AllowDestructive: accepting the lock is not accepting the loss.
	AcceptBlocking string

	// AllowDestructive is the typed acknowledgement that the statement may
	// discard live data or structure: a dropped column, constraint, NOT
	// NULL, or index. Without it such a statement is refused before
	// anything runs, with reason destructive-change, on every route it
	// could take. It must name the resolved schema-qualified target table
	// exactly — for a DROP INDEX, the index's owning table; empty means
	// destructive statements are refused. A value naming any other table
	// returns [ErrAllowDestructiveMismatch], an [AcknowledgementMismatchError]. It acknowledges only the loss:
	// the statement still meets every other gate, so a statement that also
	// needs Force or AcceptBlocking needs both. [RunDesired] rejects it.
	AllowDestructive string

	// AcceptDefaultWriteWindow is the typed acknowledgement that an online
	// ATTACH PARTITION may refuse writes to the parent's DEFAULT partition
	// inside the new bound, from when the attach adds the CHECK that
	// excludes the bound from it until the attach commits. Without it an
	// online attach on a parent with a DEFAULT partition is refused before
	// anything is added. It must name the resolved schema-qualified
	// partitioned table exactly; empty means that refusal stands. A value
	// naming any other table returns [ErrAcceptDefaultWriteWindowMismatch],
	// an [AcknowledgementMismatchError]. It changes nothing else, and Force,
	// which runs the blocking ATTACH as written, takes no window to accept,
	// so the two are mutually exclusive. [RunDesired] rejects it.
	AcceptDefaultWriteWindow string

	// MaxTableSizeBytes is the threshold above which a blind bounded
	// attempt of the submitted form is refused, measured as the table's
	// full on-disk footprint: heap, indexes, and TOAST, all partitions.
	// Substituted safer sequences and planner-proven online idioms are not
	// size-guarded — long work on large tables is their purpose.
	MaxTableSizeBytes int64

	// Budget bounds every executed step: brief steps under lock and
	// statement timeouts, concurrent index builds and constraint
	// validation under their overall bounds.
	Budget executor.SequenceBudget

	// Retry is the bounded retry policy when native DDL exceeds its lock
	// budget. The zero value uses [executor.DefaultRetryPolicy]; a
	// partially configured policy is rejected by the executor.
	Retry executor.RetryPolicy

	// CopySwap is the policy for a statement the router assigns to the
	// copy-and-swap backend. A statement the router keeps on the native
	// backend never reads it; a statement routed to copy-and-swap is
	// refused unless CopySwap.Enabled opens the route, and cannot run
	// without CopySwap.Connection.
	CopySwap CopySwapOptions

	// Connection is the connection target the run opens dedicated sessions
	// from when a statement needs one the pool cannot supply: a CREATE INDEX,
	// ADD PRIMARY KEY, or ADD UNIQUE on a partitioned table, or an ADD
	// FOREIGN KEY on one before PostgreSQL 18, takes the parent's table lock
	// on a session of its own, and so do an ATTACH PARTITION ... FOR VALUES
	// run as the online attach, checked before its shape, and a row
	// security change through
	// [RunRowSecurity], [RunReviewedRowSecurity], or
	// [RunReviewedCreateWithRowSecurity]. It must reach the database the
	// pool was dialed with, which the run proves before it opens anything; a run that
	// needs it and finds it unset
	// returns [ErrConnectionRequired]. The CLI always sets it. A statement
	// that needs no dedicated session never reads it.
	Connection dbconn.Config

	// Logger receives decision diagnostics (routing, preflight, execution
	// transitions) at Debug; nil discards them. A copy-and-swap's catch-up
	// also writes Info and Warn records here when it requeues a batch
	// (applier.CatchupOptions.Logger lists them).
	Logger *slog.Logger

	// Audit receives the operator records; nil discards them. A deliberate
	// safety override (the force, destructive, blocking, block-writes, and
	// restart acknowledgements) is recorded at Warn, and a resumed
	// copy-and-swap run, and a run lock other sessions hold while the run
	// waits for it, at Info. The verdict's Forced field is the
	// machine-readable record of an override and is always set, so the
	// run's outcome never depends on this logger; the CLI wires an
	// always-on stderr handler here so these records are visible even
	// without diagnostics.
	Audit *slog.Logger

	// Progress, when set, is the tracker the whole call reports to, for the
	// caller to poll from another goroutine while the call runs; nil
	// reports nothing. The call owns the tracker's lifecycle: it calls
	// Start and Finish, and one tracker serves one call at a time. See
	// [Run] and [RunDesired] for the steps each reports. It replaces
	// CopySwap.Copier.Tracker, which must be left nil when it is set.
	Progress *progress.Tracker

	// RunLock, when set, is a caller-named advisory lock every entry point
	// that executes holds exclusively for the whole call, on a session of
	// their own opened from Connection, which it requires (LK-6). The lock
	// is taken before anything is planned and released as the call returns.
	// Other sessions holding the key for the whole RunLock.Wait refuse the
	// call with reason run-lock-held, naming them, and nothing runs. A key
	// lost while the call runs cancels the statement in flight, stops the
	// run before its next statement, and returns an error matching
	// dbconn.ErrRunLockLost; an executed outcome becomes failed. Nil holds
	// no lock.
	RunLock *RunLock
}

// DefaultOptions is the sanctioned starting point for an embedding caller:
// the same budgets, size guard, and retry policy the CLI's flag defaults
// wire. These are defaults to tune, not a recommendation — a large table
// needs a more generous concurrent-build and validate bound, a hot table a
// tighter lock budget. Force, AllowDestructive, Logger, and Audit stay
// zero: overriding safety and receiving diagnostics are always deliberate
// choices.
func DefaultOptions() Options {
	return Options{
		MaxTableSizeBytes: 1 << 30,
		Budget: executor.SequenceBudget{
			Brief:      executor.Budget{LockTimeout: 3 * time.Second, StatementTimeout: 30 * time.Second},
			Concurrent: executor.ConcurrentBudget{Overall: 30 * time.Minute},
			Validate:   executor.ValidateBudget{LockTimeout: 3 * time.Second, Overall: 30 * time.Minute},
		},
		Retry: executor.DefaultRetryPolicy(),
	}
}

// logger returns the diagnostics logger, discarding when the caller wired
// none.
func (o Options) logger() *slog.Logger {
	if o.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Logger
}

// audit returns the audit logger, discarding when the caller wired none —
// the same split Logger has, so the library never writes to the host
// process's stderr behind an embedder's logging stack.
func (o Options) audit() *slog.Logger {
	if o.Audit == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Audit
}

// validate rejects an unrunnable policy at the front door, before any
// database work, so the documented "the zero value is not a runnable
// policy" contract holds on every path — not only the paths that happen to
// reach the size guard. Budgets and the retry policy carry their own
// validation in the executor.
func (o Options) validate() error {
	if o.MaxTableSizeBytes <= 0 {
		return fmt.Errorf("migrate: Options.MaxTableSizeBytes must be positive, got %d; DefaultOptions is the sanctioned starting point", o.MaxTableSizeBytes)
	}
	if o.Force != "" && o.AcceptBlocking != "" {
		return errors.New("migrate: Options.Force and Options.AcceptBlocking are mutually exclusive; a statement reaches one routing decision and one acknowledgement names it")
	}
	if o.Force != "" && o.AcceptDefaultWriteWindow != "" {
		return errors.New("migrate: Options.Force and Options.AcceptDefaultWriteWindow are mutually exclusive; the forced ATTACH runs as written and opens no DEFAULT partition write window to accept")
	}
	if o.CopySwap.Restart != "" && (o.Force != "" || o.AcceptBlocking != "") {
		return errors.New("migrate: Options.CopySwap.Restart acknowledges a copy-and-swap run starting over, which Options.Force and Options.AcceptBlocking both route away from; name one acknowledgement")
	}
	if o.CopySwap.SlotLagCeilingBytes < 0 {
		return fmt.Errorf("migrate: Options.CopySwap.SlotLagCeilingBytes must not be negative, got %d; zero takes the one GiB default", o.CopySwap.SlotLagCeilingBytes)
	}
	if err := o.CopySwap.validateLockBudgets(); err != nil {
		return err
	}
	if o.Progress != nil && o.CopySwap.Copier.Tracker != nil {
		return errors.New("migrate: Options.Progress reports the copy along with every other step; leave Options.CopySwap.Copier.Tracker nil")
	}
	return o.validateRunLock()
}

// retry returns the retry policy, preserving the safe defaults for a
// zero-valued policy while leaving partially configured or invalid
// policies for the executor to reject.
func (o Options) retry() executor.RetryPolicy {
	if o.Retry == (executor.RetryPolicy{}) {
		return executor.DefaultRetryPolicy()
	}
	return o.Retry
}

// Run drives one schema change end to end: gate the statement type,
// resolve the target, classify and route the statement exactly as a dry
// run would, execute the routed SQL — the planner's safer native sequence
// by default when the submitted form blocks — and end in exactly one
// verdict.
//
// The verdict-and-error contract has three shapes. A refusal returns the
// refusal verdict and a nil error; the caller maps it to its refusal exit
// path. An execution failure returns the failed verdict — the stable
// executor code plus the committed prefix — together with the operational
// error; the verdict is the error's machine-readable twin. An error with a
// zero verdict means the pipeline stopped before reaching a verdict (a
// resolution, introspection, or acknowledgement error) and nothing was
// executed. A fourth outcome exists only under Options.AcceptBlocking: an
// eligible gate refusal the operator acknowledged commits as
// [verdict.OutcomeExecutedWithoutOnlineSafety] with a nil error, and the
// caller maps it to its own exit path — never the online-safe one. A
// statement the router assigns to the copy-and-swap backend runs through
// the shadow table under Options.CopySwap and commits as
// [verdict.OutcomeExecutedViaCopyAndSwap]; a failure on that path leaves a
// checkpoint row the next Run over the same statement resumes from. That
// rerun goes back through copy-and-swap whatever it would route to
// against the table's shape by then, since a run stopped after its swap
// committed has already put the statement's shape live; it still meets
// the destructive gate below. While such a row stands, any other
// statement on the table is refused with cause copy-and-swap-run-stopped
// and nothing runs, unless Options.CopySwap.Restart names the table.
//
// A statement that discards live data or structure — a dropped column,
// constraint, NOT NULL, or (on the accepted blocking path) index — is
// refused with reason destructive-change before any route runs it, unless
// Options.AllowDestructive names its table; an acknowledged run's verdict
// carries AllowedDestructive.
//
// A statement statement.ParseOneRemovingComments removed comments from runs
// as the statement without them, and every verdict Run returns for it
// carries CommentsRemoved. A commented statement from statement.ParseOne
// keeps its comments, and Run returns statement.ErrCommentLoss, with a zero
// verdict, where it would reprint the statement.
//
// The plain DROP INDEX of an invalid index of a partitioned table, the
// leftover of an unfinished partitioned index build, runs as the proven
// drop of that leftover ([RunsUnfinishedPartitionedIndexDrop]): under the
// destructive acknowledgement and no other, it drops the index only once
// the table's advisory lock is free, no index build runs on the tree, and
// the index, read again by OID under the tree's ACCESS EXCLUSIVE lock, is
// still invalid, and commits as [verdict.OutcomeExecuted]. Another session
// holding the table's lock, a build in flight, and drift are failed
// verdicts with their codes, and nothing is dropped.
//
// A bare table name resolves on the pool's own search_path, so two pools
// with different paths can address different tables from the same
// statement text. Run's own catalog reads — the resolve, the kind of an
// index a DROP INDEX names, and the accept-blocking lookup — are
// pg_catalog-qualified whatever that path
// lists; a pool from dbconn.NewPool also drops a shadowing pg_catalog
// entry on every session, which the engine's other reads rely on (CO-9,
// docs/schemabot-integration.md).
//
// With Options.Progress set, Run reports to it as a run of one step: it
// starts the tracker with operation admitting while it gates, resolves,
// routes, and preflights, reports the statement as step 1 once it
// executes, and finishes the tracker as it returns — finished for an
// executed verdict, failed for a refusal or a failure. While the step runs
// the detail names what is executing now: each statement of a safer
// sequence in turn with its own operation, a concurrent index build with
// the server's build counters, and for a copy-and-swap the copy, a live
// run's catch-up, and the verification pass, each with its counters.
//
// With Options.RunLock set, Run holds that lock for the whole call, as the
// field describes: taken and confirmed from the pool before the statement
// is gated against the catalog, and released as Run returns.
//
// Run does not close the pool; one pool serves any number of calls.
func Run(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options) (v verdict.Verdict, err error) {
	opts.startProgress(1)
	defer func() { opts.finishProgress(v.Outcome, err) }()
	v, err = holdRunLock(ctx, pool, opts,
		func(e *dbconn.RunLockHeldError) verdict.Verdict {
			return runLockHeldVerdict(st.SQL(), qualified(st), e)
		},
		runLockLostVerdict,
		func(ctx context.Context, _ *dbconn.RunLockSession) (verdict.Verdict, error) {
			return run(ctx, pool, st, opts, 1, nil, nil, nil, nil)
		})
	if v.Outcome != "" {
		v = DiscloseCommentsRemoved(st, v)
	}
	return v, err
}

// DiscloseCommentsRemoved returns v, a verdict reached for st, saying
// whether st's comments were removed before it was gated and planned, and
// naming st by its Shown form where v names it by the blanked text, so a
// verdict never shows the runs of spaces that replaced the comments. Run
// applies it to every verdict it returns; a host that reports a verdict it
// reached without Run, such as Gate's or AdmitDestructive's, applies it too.
func DiscloseCommentsRemoved(st statement.Statement, v verdict.Verdict) verdict.Verdict {
	v.CommentsRemoved = st.CommentsRemoved()
	if v.Statement == st.SQL() {
		v.Statement = st.Shown()
	}
	return v
}

// run is Run for a statement that may be a diff-planned index adoption,
// constraint validation, or drop: when adopts is set, st takes over that
// index, when validates is set, st validates that constraint, and when
// dropped is set, st drops that column, constraint, or NOT NULL, and when
// renames is set, st renames that index. In every case execution checks the
// planned definition again under the table's lock before acting on it.
func run(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject, renames *schemadiff.IndexRename) (verdict.Verdict, error) {
	v, err := runStatement(ctx, pool, st, opts, step, adopts, validates, dropped, renames)
	return WithServerError(v, err), err
}

// runStatement is run before a failed verdict records the server error
// that failed it.
func runStatement(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject, renames *schemadiff.IndexRename) (verdict.Verdict, error) {
	if err := opts.validate(); err != nil {
		return verdict.Verdict{}, err
	}
	logger := opts.logger()
	gated, gateRefused, err := GateWithCatalog(ctx, pool, st)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if gateRefused {
		// The passthrough runs the submitted statement as-is inside an
		// engine-owned transaction, which a concurrent form cannot run in;
		// a refused concurrent drop of a partitioned index names the plain
		// drop to submit instead.
		if proof, ok := AcceptedRefusal(opts.AcceptBlocking, gated); ok && !st.Concurrent() {
			// The acknowledged passthrough: the refusal stands as
			// analysis, and the refused statement runs as-is under the
			// brief budgets instead of not at all.
			return acceptBlocking(ctx, pool, st, gated, proof, opts, step)
		}
		return gated, nil
	}
	if RunsUnfinishedPartitionedIndexDrop(st) {
		if adopts != nil || validates != nil || dropped != nil || renames != nil {
			return verdict.Verdict{}, fmt.Errorf("%w: the drop of an unfinished partitioned index build's leftover carries no adoption, validation, drop, or rename check",
				executor.ErrInvariantViolation)
		}
		return runUnfinishedPartitionedIndexDrop(ctx, pool, st, opts, step)
	}
	if st.Kind() == statement.KindRenameIndex {
		if adopts != nil || validates != nil || dropped != nil {
			return verdict.Verdict{}, fmt.Errorf("%w: an index rename carries no adoption, validation, or drop check", executor.ErrInvariantViolation)
		}
		return renameIndex(ctx, pool, st, opts, step, renames, logger)
	}
	if renames != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: planned statement %q carries the rename of index %s but is not an index rename",
			executor.ErrInvariantViolation, st.SQL(), renames.Index)
	}
	if st.Kind() == statement.KindAddEnumValue {
		return addEnumValue(ctx, pool, st, opts, step, logger)
	}
	if st.Kind() == statement.KindCreateEnumType {
		return createEnumType(ctx, pool, st, opts, step, logger)
	}
	if st.Kind() == statement.KindCreateExtension {
		return createExtension(ctx, pool, st, opts, step, logger)
	}
	if st.Kind() == statement.KindCreateSequence {
		return createSequence(ctx, pool, st, opts, step, logger)
	}
	if st.Kind() == statement.KindCreateTable {
		// Past the gate, a CREATE TABLE is the PARTITION OF the online
		// create of a partition takes.
		return onlineCreatePartition(ctx, pool, st, opts, step, logger)
	}
	st, err = resolveTarget(ctx, pool, st, logger)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if opts.Force != "" {
		if err := checkForceAck(st, opts.Force); err != nil {
			return verdict.Verdict{}, err
		}
	}
	if opts.CopySwap.Restart != "" {
		if err := checkRestartAck(st, opts.CopySwap.Restart); err != nil {
			return verdict.Verdict{}, err
		}
	}
	if opts.CopySwap.BlockWrites != "" {
		if err := checkBlockWritesAck(st, opts.CopySwap.BlockWrites); err != nil {
			return verdict.Verdict{}, err
		}
	}
	if opts.AllowDestructive != "" {
		if err := checkAllowDestructiveAck(qualified(st), opts.AllowDestructive); err != nil {
			return verdict.Verdict{}, err
		}
	}
	if opts.AcceptDefaultWriteWindow != "" {
		if err := checkAcceptDefaultWriteWindowAck(st, opts.AcceptDefaultWriteWindow); err != nil {
			return verdict.Verdict{}, err
		}
	}

	facts, err := LiveFacts(ctx, pool, st)
	if err != nil {
		return verdict.Verdict{}, err
	}
	canonical, err := statement.Canonical(st.SQL())
	if err != nil {
		return verdict.Verdict{}, err
	}
	classified, err := planner.Classify(canonical, facts.Classifier)
	if err != nil {
		return verdict.Verdict{}, err
	}
	routed := router.Route([]planner.Plan{classified})
	rs := routed.Statements[0]
	logger.Debug("statement routed",
		"route", string(classified.Route), "disposition", string(rs.Disposition))

	// A stopped copy-and-swap run on the table decides what runs next, not
	// the route: its own statement resumes it through copy-and-swap however
	// it routes against the shape the run may already have swapped in, and
	// any other statement is refused before it changes the table under it.
	stopped, err := findStoppedRun(ctx, pool, st.Schema(), st.Table())
	if err != nil {
		return verdict.Verdict{}, err
	}
	if stopped.blocks(st, opts) {
		return copySwapRunStoppedVerdict(st, qualified(st), stopped, true), nil
	}
	resumes := stopped.resumedBy(st)
	if err := checkDropRoute(rs, dropped); err != nil {
		return verdict.Verdict{}, err
	}
	if opts.CopySwap.Restart != "" && !resumes {
		if err := checkRestartRoute(st, rs); err != nil {
			return verdict.Verdict{}, err
		}
	}
	// INV: RF-10 — a statement that discards live data or structure is
	// refused before any route runs it, unless the acknowledgement names
	// its table; every disposition below is reached only past this gate.
	allowedDestructive := false
	if destructive := destructiveOperations(rs); len(destructive) > 0 {
		if opts.AllowDestructive == "" {
			return destructiveChangeVerdict(st, destructive)
		}
		allowedDestructive = true
		auditAllowDestructive(opts.audit(), st, qualified(st))
	}
	// A route the policy has not opened refuses here, ahead of the restart
	// audit line: an acknowledgement is audited only by a run that acts on
	// it, and the closed route acts on nothing. copyAndSwap keeps its own
	// gate for callers that reach it directly.
	if refusesClosedCopySwap(rs, resumes, opts) {
		return closedCopySwapVerdict(st, rs, resumes, opts), nil
	}
	if resumes {
		if v, refused, err := refuseOtherModeRun(st, stopped, opts); refused || err != nil {
			return v, err
		}
	}
	if opts.CopySwap.Restart != "" {
		auditRestart(opts.audit(), st)
	}

	// A lone SET NOT NULL on a column the live table already holds NOT NULL
	// has nothing to run: the safer sequence would only scan the table to
	// prove what the catalog already says.
	heldColumn, held, err := notNullAlreadyHeld(st, facts.Classifier)
	if err != nil {
		return verdict.Verdict{}, err
	}

	var v verdict.Verdict
	switch {
	case resumes:
		// The stopped run's statement goes back to the route that started
		// it, Options.Force included: the override chooses a native attempt
		// over a shadow table, and this change already has one. The resume
		// is an operator record, not a diagnostic: a run that picks up
		// another run's shadow and slot says so without --debug. The row
		// was read without the table lock, so the record names the attempt:
		// the lock and the preflight that follow decide whether it goes
		// ahead, and a refusal reports its own verdict.
		opts.audit().Info("attempting to resume a stopped copy-and-swap run",
			"schema", st.Schema(), "table", st.Table(), "phase", stopped.cp.Phase.String(),
			"last_saved", stopped.cp.UpdatedAt, "route", string(classified.Route))
		v, err = copyAndSwap(ctx, pool, st, opts, step, logger)
	case held:
		v, err = runNotNullAlreadyHeld(ctx, pool, st, heldColumn)
	default:
		v, err = dispatch(ctx, pool, st, canonical, rs, opts, step, adopts, validates, dropped, logger)
	}
	if allowedDestructive && v.Outcome != "" {
		v.AllowedDestructive = true
	}
	return v, err
}

// dispatch runs a routed statement that is past the front door's
// acknowledgement gates down the path its disposition names.
func dispatch(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, canonical string,
	rs router.Statement, opts Options, step int, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject,
	logger *slog.Logger) (verdict.Verdict, error) {
	switch rs.Disposition {
	case router.DispositionExecute:
		if rs.Backend == router.BackendCopyAndSwap {
			// dispatch never runs a resume, which goes back to
			// copy-and-swap before it.
			if runsPartitionedRetype(rs, false, opts) {
				return partitionedRetype(ctx, pool, st, rs, opts, step, logger)
			}
			if opts.Force == "" {
				return copyAndSwap(ctx, pool, st, opts, step, logger)
			}
			// The acknowledged override keeps its one meaning: the
			// submitted form runs natively as a blind bounded attempt
			// instead of through the shadow table.
			auditForce(opts.audit(), st, rs)
			return execute(ctx, pool, st, []string{canonical}, rs.Plan, false, true, opts, step, adopts, validates, dropped, logger)
		}
		execSQL := rs.ExecSQL
		substituted := len(execSQL) != 1 || execSQL[0] != rs.Statement
		forced := substituted && opts.Force != ""
		if forced {
			// The acknowledged override: run the submitted form as a
			// blind bounded attempt instead of the safer sequence.
			execSQL, substituted = []string{canonical}, false
			auditForce(opts.audit(), st, rs)
		}
		return execute(ctx, pool, st, execSQL, rs.Plan, substituted, forced, opts, step, adopts, validates, dropped, logger)
	case router.DispositionRewriteRequired:
		if opts.Force == "" {
			// An ATTACH PARTITION ... FOR VALUES runs as the online
			// attach, which builds from the catalog the proofs the planner
			// cannot construct from the statement.
			attaches, err := preflight.RoutesToOnlineAttach(st.SQL())
			if err != nil {
				return verdict.Verdict{}, err
			}
			if attaches {
				return onlineAttach(ctx, pool, st, opts, step, logger)
			}
			return rewriteRequiredVerdict(st, rs)
		}
		auditForce(opts.audit(), st, rs)
		return execute(ctx, pool, st, []string{canonical}, rs.Plan, false, true, opts, step, adopts, validates, dropped, logger)
	case router.DispositionUnavailable:
		if opts.Force == "" {
			return backendUnavailableVerdict(st, rs), nil
		}
		auditForce(opts.audit(), st, rs)
		return execute(ctx, pool, st, []string{canonical}, rs.Plan, false, true, opts, step, adopts, validates, dropped, logger)
	case router.DispositionRefuse:
		// A planner refusal means no known safe path — there is nothing
		// bounded to acknowledge, so the force acknowledgement does not
		// apply.
		return routeRefusalVerdict(st, rs), nil
	default:
		// A disposition this build does not know is a router version
		// skew; refuse to act rather than guess.
		return verdict.Verdict{}, fmt.Errorf("unknown disposition %q", rs.Disposition)
	}
}

// resolveTarget qualifies an unqualified statement against the session's
// search_path exactly once and re-emits it in schema-qualified form, so
// every later stage — facts, classification, the planner's safer sequences,
// preflight, and the executor — names the same relation regardless of any
// session's search_path. The executor's own unqualified-table refusals
// stay: this is the front door resolving its caller's intent, not the
// executor trusting a name. Statements already qualified (or without a
// table target) pass through unchanged.
func resolveTarget(ctx context.Context, pool *pgxpool.Pool, st statement.Statement,
	logger *slog.Logger) (statement.Statement, error) {
	if st.Schema() != "" || st.Table() == "" {
		return st, nil
	}
	// Re-emitting goes through the deparser, which drops comments; refuse
	// commented input instead of silently discarding content.
	if err := statement.CheckNoComments(st.SQL()); err != nil {
		return statement.Statement{}, err
	}
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot resolve the name to another relation's schema.
	// to_regclass itself still resolves the bare name on that path: that
	// is the caller's intent this function exists to honor.
	const q = `
		SELECT n.nspname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass(pg_catalog.quote_ident($1))`
	var schema string
	err := pool.QueryRow(ctx, q, st.Table()).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return statement.Statement{}, fmt.Errorf("%w: %s is not visible on the session search_path",
			preflight.ErrTableNotFound, st.Table())
	}
	if err != nil {
		return statement.Statement{}, fmt.Errorf("resolve %s against search_path: %w", st.Table(), err)
	}
	logger.Debug("unqualified table resolved", "table", st.Table(), "schema", schema)
	return qualifyStatement(st, schema)
}

// qualifyStatement re-emits an unqualified st with its table in schema, as
// the deparser renders it. Run executes, and reports, the statement in this
// form, so a dry run that reports the apply's verdict qualifies it the same
// way.
func qualifyStatement(st statement.Statement, schema string) (statement.Statement, error) {
	sql, err := statement.Qualify(st.SQL(), schema)
	if err != nil {
		return statement.Statement{}, fmt.Errorf("qualify %s as %s.%s: %w", st.Table(), schema, st.Table(), err)
	}
	return statement.ParseOne(sql)
}

// ErrForceMismatch means the force acknowledgement named a table other than
// the statement's resolved target. Nothing has executed. The error is an [AcknowledgementMismatchError] carrying both tables.
var ErrForceMismatch = errors.New("the force acknowledgement must name the resolved target table")

// checkForceAck validates the force acknowledgement: it must name the
// resolved schema-qualified target table exactly, proving the operator
// names the relation whose lock they are accepting. A mismatch is a usage
// error — nothing has executed.
func checkForceAck(st statement.Statement, ack string) error {
	if ack == qualified(st) {
		return nil
	}
	return ackForce.mismatch(qualified(st), ack)
}

// auditForce records the override decision before anything executes: the
// operator chose the submitted form over the engine's routing. The record
// is warn-level and unconditional — an audit trail must not depend on
// diagnostics being enabled — and the verdict's Forced field is its
// machine-readable twin.
func auditForce(audit *slog.Logger, st statement.Statement, rs router.Statement) {
	audit.Warn("forced execution of submitted form",
		"table", qualified(st),
		"kind", st.Kind().String(),
		"disposition", string(rs.Disposition))
}

// execute runs execSQL through the sequence executor: the planner's safer
// sequence when one was substituted, otherwise the submitted form. A forced
// run bypasses the sequence executor's shape admission — the acknowledged
// override runs the submitted form as one blind bounded attempt, whatever
// its kind — so it goes through the optimistic executor directly, under the
// same brief budgets. Blind attempts of the submitted form — including
// forced ones — are size-guarded unless every operation in the plan is
// proven catalog-only (planner.ProvenCatalogOnly): such a statement reads
// and writes no rows, so its cost does not grow with the table. Substituted
// sequences and planner-proven online idioms are not size-guarded — long
// work on large tables is their purpose, and every brief step is still
// budget-bounded. Before anything runs, the
// connected role is checked at the tier the routed steps actually need
// (engine-role contract), so a role that would die mid-change is refused
// with the exact provisioning statement instead.
func execute(ctx context.Context, pool *pgxpool.Pool, st statement.Statement,
	execSQL []string, plan planner.Plan, substituted, forced bool,
	opts Options, step int, adopts *schemadiff.IndexAdoption, validates *schemadiff.ConstraintValidation, dropped *schemadiff.DroppedObject, logger *slog.Logger) (verdict.Verdict, error) {
	// An adoption or a validation is diff-planned SQL, which is never
	// forced: the override exists for a submitted statement the router
	// would substitute or decline.
	if forced && adopts != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: a forced attempt cannot carry the adoption of index %s",
			executor.ErrInvariantViolation, adopts.Index)
	}
	if forced && validates != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: a forced attempt cannot carry the validation of constraint %s",
			executor.ErrInvariantViolation, validates.Constraint)
	}
	if forced && dropped != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: a forced attempt cannot carry the drop of %s %s",
			executor.ErrInvariantViolation, dropped.Kind, dropped.Name)
	}
	if adopts != nil && validates != nil {
		// The diff plans an adoption and a validation as separate
		// statements; one statement carrying both is outside its contract.
		return verdict.Verdict{}, fmt.Errorf("%w: one statement cannot carry both the adoption of index %s and the validation of constraint %s",
			executor.ErrInvariantViolation, adopts.Index, validates.Constraint)
	}
	if dropped != nil && validates != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: one statement cannot carry both the drop of %s %s and the validation of constraint %s",
			executor.ErrInvariantViolation, dropped.Kind, dropped.Name, validates.Constraint)
	}
	if dropped != nil && adopts != nil && dropped.Kind != schemadiff.DroppedConstraint {
		// Only a constraint replaced in place drops and adopts at once:
		// its new index takes the place of the old constraint's.
		return verdict.Verdict{}, fmt.Errorf("%w: one statement cannot carry both the drop of %s %s and the adoption of index %s",
			executor.ErrInvariantViolation, dropped.Kind, dropped.Name, adopts.Index)
	}
	limit := opts.MaxTableSizeBytes
	if !sizeGuardApplies(plan, substituted) {
		limit = preflight.NoSizeLimit
	}
	pt, err := preflight.CheckTable(ctx, pool, st.Schema(), st.Table(), limit)
	if sizeErr, ok := errors.AsType[*preflight.SizeError](err); ok {
		return sizeGuardVerdict(st, sizeErr, forced), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	serverMajor, err := dbconn.ServerMajor(ctx, pool)
	if err != nil {
		return verdict.Verdict{}, err
	}
	// A CREATE INDEX on a partitioned table runs as the partition-aware
	// index build, an ADD PRIMARY KEY or ADD UNIQUE as the partitioned key
	// build, and an ADD FOREIGN KEY before PostgreSQL 18 as the partitioned
	// foreign key build, which no step list can carry; the key and the
	// foreign key are routed on the submitted statement, because the
	// planner's steps for them are a plain table's USING INDEX sequence and
	// NOT VALID then VALIDATE. A forced submitted form is the operator's
	// override of that routing and meets the partitioned-parent refusal like
	// any other step list.
	buildsPartitioned, buildsKey, buildsForeignKey := false, false, false
	if pt.Partitioned() && !forced {
		if buildsPartitioned, err = preflight.RoutesToPartitionedIndexBuild(execSQL); err != nil {
			return verdict.Verdict{}, err
		}
		if buildsKey, err = preflight.RoutesToPartitionedKeyBuild(st.SQL()); err != nil {
			return verdict.Verdict{}, err
		}
		if buildsForeignKey, err = preflight.RoutesToPartitionedForeignKeyBuild(serverMajor, st.SQL()); err != nil {
			return verdict.Verdict{}, err
		}
	}
	routesToPartitionedBuild := buildsPartitioned || buildsKey || buildsForeignKey
	if !routesToPartitionedBuild {
		if err := preflight.CheckPartitionSupport(pt, serverMajor, execSQL); err != nil {
			if partitionErr, ok := errors.AsType[*preflight.UnsupportedPartitionedParentError](err); ok {
				return partitionedParentVerdict(st, partitionErr, forced)
			}
			return verdict.Verdict{}, err
		}
	}
	tier, err := preflight.RequiredTier(execSQL)
	if err != nil {
		return verdict.Verdict{}, err
	}
	priv, err := preflight.CheckPrivileges(ctx, pool, st.Schema(), st.Table(),
		preflight.Requirement{Tier: tier})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(st, privErr, forced), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	logger.Debug("privilege preflight passed",
		"role", priv.Role(), "owner", priv.Owner(), "tier", tier.String())
	logger.Debug("preflight passed",
		"table", qualified(st), "total_bytes", pt.TotalBytes(), "limit_bytes", limit)
	if substituted {
		logger.Debug("substituting safer native sequence",
			"table", qualified(st), "steps", len(execSQL))
	}

	if buildsPartitioned {
		return partitionedIndexBuild(ctx, pool, pt, st, opts, step, logger)
	}
	if buildsKey {
		return partitionedKeyBuild(ctx, pool, pt, st, opts, step, logger)
	}
	if buildsForeignKey {
		return partitionedForeignKeyBuild(ctx, pool, pt, st, opts, step, logger)
	}

	retry := opts.retry()
	start := time.Now()
	var rep executor.SequenceReport
	if forced {
		err = executor.ExecuteNativeAsStep(ctx, pool, pt, st, opts.Budget.Brief, retry, opts.runStep(step))
	} else {
		rep, err = executor.RunSequenceAsStep(ctx, pool, pt, execSQL, opts.Budget, retry, adopts, validates, dropped, opts.runStep(step))
	}
	elapsed := time.Since(start)
	if v, refused := execRefusal(st, err, substituted, forced, onlineIdiomPlan(plan)); refused {
		logger.Debug("execution refused",
			"reason", string(v.Reason), "cause", string(v.Cause), "attempts", v.Attempts, "elapsed", elapsed)
		return v, nil
	}
	if err != nil {
		// Everything else is an operational failure, not a refusal: the
		// typed *SequenceStepError names the failed step and the committed
		// prefix that remains, and an *InvalidIndexError carries the
		// operator recovery guidance. The failed verdict is the error's
		// machine-readable twin — the stable executor code, the failed
		// step, and the committed prefix — while the error itself still
		// returns, so the caller's operational-error exit applies, not its
		// refusal exit.
		v := failureVerdict(st, err, rep, forced)
		logger.Debug("execution failed",
			"code", v.Code, "failed_step", v.FailedStep, "committed_steps", len(v.ExecutedSQL), "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(st), err)
	}
	logger.Debug("schema change committed",
		"table", qualified(st), "steps", len(execSQL), "elapsed", elapsed)

	v := verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Table:     qualified(st),
		Forced:    forced,
		Detail: fmt.Sprintf("committed within budgets (lock %s, statement %s): the change was effectively instant",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout),
	}
	if substituted {
		v.ExecutedSQL = execSQL
		v.Detail = saferSequenceDetail(len(execSQL))
	}
	if forced {
		v.Detail = fmt.Sprintf("forced: the submitted form ran as-is under budgets (lock %s, statement %s), overriding the engine's routing",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout)
	}
	describeDetach(&v, rep, opts.Budget.Brief)
	describeParentTablespace(&v, plan)
	v.StatisticsRefresh = refreshRetypedStatistics(ctx, pool, pt, st, opts.Budget.Brief, logger)
	v.Detail += statisticsDetail(v.StatisticsRefresh)
	return v, nil
}

// refreshRetypedStatistics re-analyzes the table after a committed
// statement that changed a column's type, since ALTER COLUMN TYPE deletes
// the column's statistics, and returns what the verdict reports about it:
// nil when the statement retyped no column. The schema change is already
// committed, so a refresh that fails does not fail the run: the result
// names the ANALYZE the operator still has to run, and the failure is
// logged with its cause.
func refreshRetypedStatistics(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable,
	st statement.Statement, b executor.Budget, logger *slog.Logger) *verdict.StatisticsRefresh {
	columns, err := retypedColumns(st)
	if err != nil {
		// Which columns changed is unknown, so the refresh runs as though
		// one did: an unneeded ANALYZE costs a sample, a skipped one leaves
		// the planner on defaults.
		logger.Warn("the committed statement did not parse back; refreshing the table's statistics in case it retyped a column",
			"table", qualified(st), "error", err)
	} else if len(columns) == 0 {
		return nil
	}
	analyze, err := executor.RefreshTableStatistics(ctx, pool, pt, b)
	if err != nil {
		logger.Warn("table statistics not refreshed after a type change",
			"table", qualified(st), "columns", columns, "pending", analyze, "error", err)
		return &verdict.StatisticsRefresh{Columns: columns, Pending: analyze}
	}
	logger.Debug("table statistics refreshed after a type change",
		"table", qualified(st), "columns", columns, "analyze", analyze)
	return &verdict.StatisticsRefresh{Columns: columns, Refreshed: true}
}

// saferSequenceDetail is the detail of a verdict whose statement ran as the
// planner's safer native sequence of steps commands, every one committed.
func saferSequenceDetail(steps int) string {
	committed := fmt.Sprintf("all %d steps committed", steps)
	if steps == 1 {
		committed = "its 1 step committed"
	}
	return "the submitted form blocks; pg-sprite ran the safer native sequence instead — " + committed
}

// statisticsDetail is the sentence a verdict's detail gains from its
// statistics refresh; empty when there was none.
func statisticsDetail(r *verdict.StatisticsRefresh) string {
	if r == nil {
		return ""
	}
	subject := "the statistics of any column whose type changed"
	if len(r.Columns) > 0 {
		subject = "the statistics of " + strings.Join(r.Columns, ", ")
	}
	if r.Refreshed {
		return "; " + subject + " were refreshed after the type change"
	}
	return "; " + subject + " were not refreshed after the type change: run " + r.Pending
}

// retypedColumns returns the columns a statement's ALTER COLUMN TYPE
// subcommands retype, each once, in statement order.
func retypedColumns(st statement.Statement) ([]string, error) {
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("parse %s for its type changes: %w", qualified(st), err)
	}
	var columns []string
	for _, op := range ops {
		if op.Kind == statement.OpAlterColumnType && !slices.Contains(columns, op.Column) {
			columns = append(columns, op.Column)
		}
	}
	return columns, nil
}

// qualified renders the statement's target table for the verdict, empty when
// the statement has none.
func qualified(st statement.Statement) string {
	if st.Table() == "" {
		return ""
	}
	if st.Schema() == "" {
		return st.Table()
	}
	return st.Schema() + "." + st.Table()
}

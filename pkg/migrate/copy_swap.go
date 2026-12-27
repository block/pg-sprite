package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrCopySwapConnectionRequired is returned by [Run] and [RunDesired] when
// a statement routes to the copy-and-swap backend and
// Options.CopySwap.Connection is unset. The route opens dedicated sessions
// of its own and needs the connection the pool was dialed with, not the
// pool alone; a library caller that builds Options by hand wires it, the
// CLI always does. It is a sentinel so an embedder can tell the missing
// wiring apart from an operational failure with [errors.Is]; nothing has
// been executed when it is returned. A connection that is set but reaches
// another database is the other wiring error,
// [CopySwapConnectionMismatchError].
var ErrCopySwapConnectionRequired = errors.New(
	"Options.CopySwap.Connection must name the database the pool was dialed with; the copy-and-swap route opens dedicated sessions from it")

// CopySwapOptions is the policy for a statement the router assigns to the
// copy-and-swap backend. The zero value keeps the route closed: Enabled is
// the opt-in, and a statement that reaches the closed route is refused. An
// opened route needs the connection the pool was built from, not the pool
// alone, because it opens dedicated sessions of its own — the table lock,
// the copy workers, the replication stream.
//
// A table that already carries the done row of an earlier copy-and-swap is
// run again without ceremony: the route replaces the row inside its own
// lock session (schemachange.RunOptions.ReplaceDone), so a second type
// change on a table — the next planned statement, or next month's — needs
// no step between the two runs. The one done row the route will not
// replace is one whose retained source still stands under its _old name
// (KeepOld): that is an open rollback window, and the run is refused until
// the operator ends it.
type CopySwapOptions struct {
	// Enabled opens the copy-and-swap route. The route is in preview: it
	// has not been exercised under production-like load, so a caller opts
	// into it deliberately, per run, rather than reaching it by default
	// whenever the router assigns a statement to the backend. While it is
	// false, a statement the router assigns to copy-and-swap is refused
	// with reason copy-and-swap-refused and cause
	// copy-and-swap-not-enabled before the route's preflight runs or
	// anything is written, on both front doors (target resolution and
	// planning still read the catalog ahead of the gate); Options.Force
	// still runs the statement natively, as it does with the route open.
	// The CLI sets it from --copy-and-swap.
	Enabled bool

	// Connection is the database the pool handed to Run was dialed with.
	// The route's dedicated sessions are opened from it. Before the
	// preflight the route proves the two reach one database on one
	// cluster, and stops with a CopySwapConnectionMismatchError when they
	// do not.
	Connection dbconn.Config

	// FreeDiskBytes is the free space the operator reports on the volume
	// the table lives on; the preflight refuses the run when the shadow and
	// its indexes would not fit, or, for a live run, when they and
	// SlotLagCeilingBytes of retained WAL would not fit together. A run
	// that resumes a stopped one is asked only for what is left to grow:
	// the shadow the stopped run built and the WAL its slot retains, both
	// read from the server, are subtracted, since the measured free space
	// already excludes them. Zero means no space, and refuses.
	FreeDiskBytes int64

	// KeepOld leaves the retained source under its derived _old name after
	// the swap, for a rollback window the operator ends by hand. False
	// drops it before the run reports done.
	KeepOld bool

	// BlockWrites, when set, declares that nothing writes the table while the
	// run lasts. The run then takes the write fence instead of a
	// replication slot and needs no logical decoding from the server; every
	// write that reaches the fence fails, so the table is offline for
	// writes until the swap, and stays offline after a stop or a crash
	// until the run is finished or discarded. It must name the resolved target table as
	// SCHEMA.TABLE, the same way Restart does, so the declaration cannot be
	// left on a script and fence another table by accident; a value naming
	// any other table returns [ErrBlockWritesMismatch], an [AcknowledgementMismatchError]. Empty runs the
	// live path: slot, stream, and catch-up. Run takes it; RunDesired
	// rejects any value with ErrBlockWritesNotSupported.
	BlockWrites string

	// Restart, when set, is the operator's acknowledgement that the run on
	// the table is to start over: whatever an earlier run left — its
	// checkpoint row, its shadow, its write fence or replication slot —
	// is discarded under the run's own lock session before a fresh shadow
	// is built (schemachange.RunOptions.Restart). It must name the
	// resolved target table as SCHEMA.TABLE, the same way Options.Force
	// does, so the acknowledgement cannot be left on a script by accident;
	// a value naming any other table returns [ErrRestartMismatch], an [AcknowledgementMismatchError],
	// and one on a statement that does not route to copy-and-swap returns
	// [ErrRestartRouteMismatch]. A leftover whose swap already committed is not discarded: the
	// change is past the point of starting over, and the run is refused
	// so it can be finished without the acknowledgement. Empty resumes a
	// leftover, as every run does. Run takes it; RunDesired rejects any
	// value with ErrRestartNotSupported.
	Restart string

	// Copier sizes the copy: its workers, the chunk sizes and the chunk
	// time they are throttled toward, the budgets of each chunk
	// transaction, and the progress tracker the copier reports to while it
	// runs. Zero values take the copier's defaults. A value the copier
	// would refuse is a wiring error refused before the preflight, like a
	// negative CheckpointInterval; so is a Copier.Pace, which a live run
	// sets itself from its stream's lag. The workers set the pool size the
	// route admits: CopySwapMinConns(Copier).
	//
	// Options.Progress is the way to observe the whole run: it reports the
	// copy, a live run's catch-up, and the verification pass, each as the
	// statement's step with its own counters, and Copier.Tracker must then
	// be left nil. Without it, Copier.Tracker is the one source of rows
	// copied; OnCheckpoint carries a key position, not a count. The host
	// builds the tracker and calls its Start before Run, since Start and
	// StartStep drop the tracker's work source and so, called while the
	// copy runs, stop the counters. The copier is the work source from the
	// copy's first chunk until just before the copy returns: the tracker
	// reports no work before the copy, after it, or through the
	// verification pass and a live run's catch-up, whose phases reach the
	// host through OnCheckpoint alone; the verdict's detail reports the
	// rows the verification pass covered. Rows copied counts this run's
	// rows only, and rows total is the source's catalog estimate, zero for
	// a table never analyzed, so a host treats a zero total as unknown and
	// a ratio over one as possible. A tracker serves one run: two runs
	// handed one tracker each make it their source, and the first to
	// finish drops the source the other still reports to.
	Copier copier.Options

	// CheckpointInterval is how often a copy in progress saves its landed
	// watermark to the checkpoint row, which is how far a run that stops
	// mid-copy resumes from, and how often OnCheckpoint hears from the
	// copy. The copy also saves once as soon as it first lands past the
	// watermark the run began from, so a copy shorter than the interval
	// still leaves a save to resume from. Zero means the Runner's default;
	// a negative value is refused before anything is read.
	CheckpointInterval time.Duration

	// SlotLagCeilingBytes is the WAL, in bytes, a live run's replication
	// slot may hold before the catch-up stops the run with a
	// *decode.SlotLagExceededError, leaving the slot and the checkpoint row
	// for the next run to resume from (applier.CatchupOptions.SlotLagCeiling).
	// Zero takes decode.DefaultSlotLagCeiling, one GiB; a negative value is
	// refused before anything is read. The preflight counts the ceiling,
	// the default included, against FreeDiskBytes beside the shadow. A run
	// that blocks writes holds no slot and does not read it. A live run
	// needs a ceiling above about a release interval and a catch-up cycle
	// of the cluster's WAL, with margin, or it stops wal-retained while its
	// stream keeps up. The CLI sets it from --slot-lag-ceiling.
	SlotLagCeilingBytes int64

	// CutoverLockAttempts is how many times the swap tries to take ACCESS
	// EXCLUSIVE on the source and the shadow before the run stops with
	// code budget-lock-exceeded, leaving the shadow and the checkpoint row
	// for the next run to resume from; the error then carries a
	// *schemachange.LockRetriesExhaustedError that names the attempts.
	// Zero takes the default, five. On an opened route a value above
	// schemachange.MaxLockAttempts, or negative, is refused before
	// anything is read. The CLI sets it from --cutover-attempts.
	CutoverLockAttempts int

	// LockTimeout is the lock_timeout of every step of the run that locks
	// the table, its shadow, or the retained source; the operator's guide
	// (docs/copy-and-swap.md, "Lock budget") lists the steps. The
	// statements that run on the caller's pool instead (the preflight
	// reads, the checkpoint table and row, the run's advisory locks, and
	// CREATE PUBLICATION) take the pool's session lock_timeout, so a host
	// builds its pool with the same value; the CLI does. A step outside the
	// cutover whose lock a reader or writer holds past it stops the run
	// with code budget-lock-exceeded and the server's lock_timeout error
	// (SQLSTATE 55P03) wrapped in the returned error, leaving the
	// checkpoint row for the next run to resume from. Zero keeps each
	// step's default, three seconds. A nonzero Copier.LockTimeout still
	// bounds the copy chunks instead, since Copier sizes the copy. On an
	// opened route a nonzero value
	// below one millisecond, or not shorter than half the steps'
	// thirty-second statement timeout, is refused before anything is
	// read, whatever the statement routes to: the swap waits for the
	// source's lock and the shadow's in one statement, so two waits must
	// fit in it, and a lock wait the statement timeout cuts short ends as
	// a statement timeout, which the cutover does not retry. The refusal
	// is a plain error, like the other Options checks.
	//
	// It also bounds each cutover attempt's wait outside the lock queue
	// for a reader or writer of the table to finish, so with
	// CutoverLockAttempts it sets the window a reader-blocked cutover
	// stops in. A live run first waits outside the lock queue, with its
	// stream still applied, for as long as all its attempts and the
	// backoffs between them would take: CutoverLockAttempts times
	// LockTimeout, plus half a second after the first attempt, one second
	// after the second, and so on — twenty seconds with the defaults. A
	// reader that holds the table past that window stops the run, with
	// code budget-lock-exceeded and an *executor.LingeringHolderError
	// naming the reader, before its row says cutover and before any lock
	// is requested. The CLI sets it from --lock-timeout, the same lock
	// budget every native step runs under.
	LockTimeout time.Duration

	// OnCheckpoint, when set, is the run's progress signal: it is called
	// after every successful save of the checkpoint row with the row as
	// saved — the phase it entered, the watermark the copy has landed, the
	// position a live run has applied through — so a host can record where
	// a run that may last hours stands. Two saves are not shown: a live
	// run that reconciles a lost slot writes its reconciling marker and
	// the resumed row straight to the store, and the hook is handed the
	// row the reconcile leaves once. The row is the row as written, so its
	// UpdatedAt is zero; a host that wants a save time uses its own clock.
	// Its ShadowProof bytes are shared with the run, so a hook that keeps
	// the row treats it as read-only. The slot, publication, and applied
	// position it carries are PostgreSQL's; an adapter that forwards the
	// row to an engine-neutral record maps them into generic metadata.
	//
	// The hook runs on the run's own goroutines and holds the run up while
	// it runs: the phase saves call it on the goroutine that called Run,
	// with the table's lock session held and, for a quiesced run, the
	// source fenced against writes; the periodic watermark saves call it
	// on the copy's saving goroutine, once the copy first lands past where
	// the run began and then every CheckpointInterval, rather than as the
	// copy lands rows, and a slow call there delays the next save.
	// It must be safe to call from either goroutine and should return
	// promptly. An error it returns stops the run there, as a failed
	// verdict with the row as that save left it, and the next run resumes
	// from the row — except at the done save, after which there is nothing
	// left to stop: the verdict is executed and its detail names the
	// error.
	OnCheckpoint func(ctx context.Context, cp checkpoint.Checkpoint) error
}

// validateLockBudgets refuses lock budgets the run could not honour,
// naming the field, before any database work: a cutover attempt count
// outside one to schemachange.MaxLockAttempts, and a lock timeout below
// PostgreSQL's one-millisecond resolution or not shorter than half the
// steps' statement timeout, since the swap waits for two locks in one
// statement and two waits that overrun it end the run with no retry. Zero
// takes each default. A closed route reads neither, so neither is checked:
// a host that shares one lock timeout between its native budget and the
// route is not refused a native statement over it.
func (o CopySwapOptions) validateLockBudgets() error {
	if !o.Enabled {
		return nil
	}
	if o.CutoverLockAttempts < 0 || o.CutoverLockAttempts > schemachange.MaxLockAttempts {
		return fmt.Errorf("migrate: Options.CopySwap.CutoverLockAttempts must be between 1 and %d, got %d; zero takes the default of five",
			schemachange.MaxLockAttempts, o.CutoverLockAttempts)
	}
	if o.LockTimeout == 0 {
		return nil
	}
	if o.LockTimeout < time.Millisecond {
		return fmt.Errorf("migrate: Options.CopySwap.LockTimeout must be at least 1ms, got %s; zero takes the default of %s",
			o.LockTimeout, dbconn.DefaultLockTimeout)
	}
	if 2*o.LockTimeout >= dbconn.DefaultStatementTimeout {
		return fmt.Errorf("migrate: Options.CopySwap.LockTimeout must be shorter than half the run's %s statement timeout, since the swap waits for two locks in one statement; got %s",
			dbconn.DefaultStatementTimeout, o.LockTimeout)
	}
	return nil
}

// runOptions is the Runner's policy for the route: the operator's two
// choices, the host's sizing, slot-lag ceiling, lock budgets, and progress
// hook, and the one setting the route fixes — a done row from an earlier
// run is replaced, since a second change on the table is the next
// statement, not a rollback window. LockTimeout reaches every step that
// locks the table, its shadow, or the retained source; the copy chunks
// keep a lock timeout the host set on Copier. The catch-up's requeue
// warnings go to the call's diagnostics logger.
func (o CopySwapOptions) runOptions(logger *slog.Logger) schemachange.RunOptions {
	steps := schemachange.Options{LockTimeout: o.LockTimeout}
	copierOpts := o.Copier
	if copierOpts.LockTimeout == 0 {
		copierOpts.LockTimeout = o.LockTimeout
	}
	return schemachange.RunOptions{
		Shadow:             steps,
		Copier:             copierOpts,
		Checksum:           checksum.Options{LockTimeout: o.LockTimeout},
		Applier:            applier.Options{LockTimeout: o.LockTimeout},
		KeepOld:            o.KeepOld,
		ReplaceDone:        true,
		Restart:            o.Restart != "",
		CheckpointInterval: o.CheckpointInterval,
		Catchup:            applier.CatchupOptions{Logger: logger, SlotLagCeiling: o.SlotLagCeilingBytes},
		Cutover: schemachange.CutoverOptions{
			Options:      steps,
			LockAttempts: o.CutoverLockAttempts,
		},
		AfterCheckpoint: func(ctx context.Context, cp checkpoint.Checkpoint) error {
			logger.Debug("copy-and-swap checkpoint saved",
				"schema", cp.Schema, "table", cp.Table, "phase", cp.Phase.String())
			if o.OnCheckpoint == nil {
				return nil
			}
			return o.OnCheckpoint(ctx, cp)
		},
	}
}

// environment is what the operator declared about the run's surroundings,
// in the form the preflight reads: a quiesced run decodes no WAL, so it
// needs none of the server's logical-decoding facilities. The slot lag
// ceiling is the one the catch-up will enforce, the default when none is
// set, so the disk check counts the WAL the slot may actually retain.
func (o CopySwapOptions) environment() preflight.CopySwapEnvironment {
	ceiling := o.SlotLagCeilingBytes
	if ceiling == 0 {
		ceiling = decode.DefaultSlotLagCeiling
	}
	return preflight.CopySwapEnvironment{
		LogicalDecoding:     o.BlockWrites == "",
		FreeDiskBytes:       o.FreeDiskBytes,
		SlotLagCeilingBytes: ceiling,
	}
}

// checkCopySwap is the route's preflight for the table:
// schemachange.CheckCopySwap under the options' environment, which asks a
// resume only for the disk left to grow and checks a run that starts over
// (Restart) as a fresh run. rows is the store the run reads its row
// from, or a row the caller already read.
func checkCopySwap(ctx context.Context, pool *pgxpool.Pool, rows schemachange.CheckpointReader, schema, table string, o CopySwapOptions) (preflight.CopySwapTarget, error) {
	start := schemachange.CopySwapResume
	if o.Restart != "" {
		start = schemachange.CopySwapRestart
	}
	return schemachange.CheckCopySwap(ctx, pool, rows, schema, table, o.environment(), start)
}

// copyAndSwap runs a statement the router assigned to the copy-and-swap
// backend through the schemachange.Runner and folds the result into one
// verdict. The verdict-and-error contract is Run's: a preflight or shadow
// refusal is a refused verdict under verdict.ReasonCopyAndSwapRefused with
// the route's own cause and a nil error; a run that stops is a failed
// verdict together with the error, and the checkpoint row it stopped at
// remains so the next run resumes it; success is
// verdict.OutcomeExecutedViaCopyAndSwap. A route the policy has not opened
// (CopySwapOptions.Enabled) is a refused verdict with cause
// copy-and-swap-not-enabled before the route checks or writes anything;
// the caller's target resolution and planning have already read the
// catalog by then. An option set
// the Runner refuses is a caller wiring error like the missing connection:
// a plain error, no verdict, before the preflight reads anything. A pool
// smaller than CopySwapMinConns is a failed verdict with the pool-too-small
// code and an error wrapping executor.ErrPoolTooSmall, also before the
// preflight, so nothing is created. A pool whose sessions cannot read when
// they started is a failed verdict with the table-lock-unconfirmed code and
// an error wrapping dbconn.ErrSessionStartHidden, before the preflight too.
// A table lock another session holds is a failed verdict with the
// table-lock-held code and an error matching *dbconn.TableLockHeldError,
// after the preflight and before the run creates anything.
func copyAndSwap(ctx context.Context, pool *pgxpool.Pool, st statement.Statement,
	opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	if !opts.CopySwap.Enabled {
		return copySwapNotEnabledVerdict(st), nil
	}
	if opts.CopySwap.Connection.URL == "" {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", ErrCopySwapConnectionRequired)
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return verdict.Verdict{}, err
	}
	runOpts := opts.CopySwap.runOptions(logger)
	if opts.Progress != nil {
		runOpts.Tracker, runOpts.Step = opts.Progress, step
	}
	runner, err := schemachange.NewRunner(opts.CopySwap.Connection, store, runOpts)
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: copy-and-swap options: %w", err)
	}
	if err := checkCopySwapConnection(ctx, pool, opts.CopySwap.Connection); err != nil {
		if errors.Is(err, dbconn.ErrSessionStartHidden) {
			return copySwapRunVerdict(st, holdNone, fmt.Errorf("migrate: %w", err))
		}
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	if err := schemachange.CheckPool(pool, opts.CopySwap.Copier); err != nil {
		return copySwapPoolVerdict(st, err), fmt.Errorf("migrate: %w", err)
	}
	target, err := checkCopySwap(ctx, pool, store, st.Schema(), st.Table(), opts.CopySwap)
	if err != nil {
		return copySwapRunPreflightVerdict(ctx, pool, st, opts.CopySwap, err)
	}
	logger.Debug("copy-and-swap preflight passed",
		"decodes_wal", target.DecodesWAL(), "keep_old", opts.CopySwap.KeepOld)

	hold := holdSlot
	if opts.CopySwap.BlockWrites != "" {
		hold = holdFence
		auditBlockWrites(opts.audit(), st)
	}
	result, err := runner.Run(ctx, pool, target, st)
	logShadowStatistics(logger, st, result)
	switch {
	case hold == holdFence && refusedAtHeldTableLock(err):
		// The run stopped at the table lock, before it touched the table:
		// any row or fence there belongs to the session holding the lock.
		hold = holdNone
	case hold == holdFence && err != nil && result.Checkpoint.Phase != checkpoint.PhaseDone:
		hold, err = fenceAfterStop(ctx, pool, store, st, err)
	}
	return copySwapOutcome(st, hold, result, err)
}

// copySwapOutcome folds what the Runner returned into Run's contract. A
// run whose row reached done is executed, whatever error rides alongside:
// the Runner returns its Result with an error only when the change is
// complete and recorded and what came after failed — the host's
// OnCheckpoint handed the done row, or the release of the lock session —
// and neither is a failed change, so the verdict says what the engine
// tables say and names the error in its detail for the operator to find.
// Any other error is folded by copySwapRunVerdict.
func copySwapOutcome(st statement.Statement, hold sourceHold, result schemachange.Result, err error) (verdict.Verdict, error) {
	if err != nil && result.Checkpoint.Phase != checkpoint.PhaseDone {
		return copySwapRunVerdict(st, hold, err)
	}
	refresh := copySwapStatistics(st, result)
	detail := copySwapDetail(result, hold == holdFence) + copySwapStatisticsDetail(refresh)
	if err != nil {
		detail += "; the change is complete and its done row saved, but the run then returned: " + err.Error()
	}
	return verdict.Verdict{
		Outcome:           verdict.OutcomeExecutedViaCopyAndSwap,
		Statement:         st.SQL(),
		Table:             qualified(st),
		Detail:            detail,
		WritesBlocked:     hold == holdFence,
		SwapLSN:           swapLSN(result),
		Verification:      copySwapVerification(result.Verification),
		StatisticsRefresh: refresh,
		RetainedTable:     retainedTable(result),
	}, nil
}

// retainedTable renders the name the retained source bears after the swap,
// schema-qualified and quoted as DROP TABLE takes it, or empty when the run
// dropped it. The name is the swap proof's OldTable, the derived name
// schemachange.OldName gives. A Result that carries no swap proof names
// nothing, so the verdict never hands out a DROP TABLE of an empty name.
func retainedTable(result schemachange.Result) string {
	if result.OldTableDropped {
		return ""
	}
	if result.Swapped.OldTable == "" {
		return ""
	}
	return pgx.Identifier{result.Swapped.Schema, result.Swapped.OldTable}.Sanitize()
}

// retainedTableRemedy is the sentence that tells the operator how to end a
// KeepOld rollback window: the DROP TABLE of old, the quoted retained
// source, and that a later copy-and-swap of the table is refused until then.
func retainedTableRemedy(old string) string {
	return fmt.Sprintf("DROP TABLE %s removes it with its indexes once it is no longer needed, "+
		"and a later copy-and-swap of this table is refused until then", old)
}

// retainedSourceRefusalDetail is the detail of the refusal a later run
// meets while an earlier run's retained source stands: the same remedy the
// earlier run's verdict gave, so the two agree when that verdict is gone.
func retainedSourceRefusalDetail(retained *schemachange.RetainedSourceError) string {
	old := pgx.Identifier{retained.Schema, retained.Table}.Sanitize()
	return fmt.Sprintf("an earlier copy-and-swap run of this table kept its retained source as %s and its rollback window is still open; %s; nothing was executed",
		old, retainedTableRemedy(old))
}

// copySwapStatistics renders the ANALYZE the run made of its shadow before
// the swap as the verdict's statistics refresh, or nil when the run has
// nothing to say: it only finished an earlier swap whose table has been
// analyzed since. Columns are the columns the statement retyped, the
// same as the native path reports, and empty for a statement that retyped
// none: the swapped-in table is a new relation, so the ANALYZE covers
// every column whatever the statement changed. Pending is the ANALYZE of
// the table under the source's name, which is the shadow once the swap has
// committed.
func copySwapStatistics(st statement.Statement, result schemachange.Result) *verdict.StatisticsRefresh {
	if result.Statistics == nil {
		return nil
	}
	columns := copySwapRetypedColumns(st)
	if result.Statistics.Analyzed {
		return &verdict.StatisticsRefresh{Columns: columns, Refreshed: true}
	}
	return &verdict.StatisticsRefresh{
		Columns: columns,
		Pending: "ANALYZE " + pgx.Identifier{result.Shadow.Schema, result.Shadow.SourceTable}.Sanitize(),
	}
}

// copySwapRetypedColumns is the statement's retyped columns for a
// copy-and-swap verdict: never nil, so the JSON field is an empty list for
// a statement that retyped none. A statement that does not parse back for
// its type changes names no column: it parsed once already to reach the
// route, and whether the new table was analyzed does not depend on which
// columns it retyped.
func copySwapRetypedColumns(st statement.Statement) []string {
	columns, err := retypedColumns(st)
	if err != nil {
		return []string{}
	}
	if columns == nil {
		return []string{}
	}
	return columns
}

// copySwapStatisticsDetail is the sentence a copy-and-swap verdict's detail
// gains from its statistics refresh; empty when there was none.
func copySwapStatisticsDetail(r *verdict.StatisticsRefresh) string {
	if r == nil {
		return ""
	}
	if r.Refreshed {
		return "; the new table was analyzed before the swap, so the planner has its statistics"
	}
	return "; the new table was not analyzed before the swap and has no planner statistics: run " + r.Pending + " as the table's owner"
}

// logShadowStatistics records the outcome of the run's ANALYZE of its
// shadow, or of its read of an earlier swap's table: a failure is a
// warning with its cause, since the verdict names only the ANALYZE still
// to run.
func logShadowStatistics(logger *slog.Logger, st statement.Statement, result schemachange.Result) {
	switch {
	case result.Statistics == nil:
		// The run only finished an earlier swap, whose table has been analyzed.
	case result.Statistics.Analyzed:
		logger.Debug("the new table was analyzed before the swap", "table", qualified(st))
	default:
		logger.Warn("the new table was not analyzed before the swap and has no planner statistics",
			"table", qualified(st), "error", result.Statistics.Err)
	}
}

// copySwapVerification renders the run's verification pass for the
// verdict, or nil when the pass compared no chunk: a run resumed after its
// swap had committed made none, and an empty table gives it nothing to
// compare. It is keyed on Chunks, not Rows: a compared chunk is a pass
// that ran, whatever number of rows it hashed.
func copySwapVerification(report checksum.Report) *verdict.Verification {
	if report.Chunks == 0 {
		return nil
	}
	return &verdict.Verification{
		Rows:      report.Rows,
		Chunks:    report.Chunks,
		Settled:   report.Settled,
		Unsettled: report.Unsettled,
		Carried:   report.Carried,
	}
}

// swapLSN renders the WAL position the run's own swap transaction read, or
// empty when the run's proof of the swap carries none: one re-derived from
// the catalog, or none at all once the retained source was gone.
func swapLSN(result schemachange.Result) string {
	if result.Swapped.SwapPosition == 0 {
		return ""
	}
	return result.Swapped.SwapPosition.String()
}

// copySwapPreflightVerdict folds a copy-and-swap preflight error into Run's
// contract: a missing privilege and a refused shape or environment are
// refused verdicts; anything else stopped the pipeline before a verdict. A
// refused shape lists every shape cause the table has, each under the class
// it declares. A table refused for having no primary key carries the
// guidance to add one, and its detail states the steps and where the guide
// is; every other key shape has no online route and carries none.
func copySwapPreflightVerdict(st statement.Statement, err error) (verdict.Verdict, error) {
	r, detail, classifyErr := classifyCopySwapPreflight(err)
	if classifyErr != nil {
		return verdict.Verdict{}, classifyErr
	}
	v := refusedVerdict(st, r, detail)
	shape, ok := errors.AsType[*preflight.UnsupportedCopySwapShapeError](err)
	if !ok {
		return v, nil
	}
	if v.Causes, err = copySwapShapeCauses(shape.Causes); err != nil {
		return verdict.Verdict{}, err
	}
	if shape.NoPrimaryKey {
		// The first cause's next step already says to add the key, so the
		// detail only links the steps rather than saying it again.
		v.Guidance = suggest.GuidanceAddIntegerPrimaryKey
		v.Detail += "; the steps to add one online are at " + suggest.PrimaryKeysGuideURL + " (guidance " + string(v.Guidance) + ")"
	}
	return v, nil
}

// copySwapShapeCauses renders a shape refusal's causes for the verdict,
// each under the class its cause declares, and fails closed on a cause
// outside the closed set, as the verdict's own cause does.
func copySwapShapeCauses(causes []preflight.CopySwapShapeCause) ([]verdict.RefusalCause, error) {
	var rendered []verdict.RefusalCause
	for _, c := range causes {
		r, ok := copySwapPreflightRefusal(c.Cause)
		if !ok {
			return nil, fmt.Errorf("%w: copy-and-swap shape refusal lists unclassified cause %q",
				executor.ErrInvariantViolation, c.Cause)
		}
		rendered = append(rendered, verdict.RefusalCause{
			Cause:    r.Cause(),
			Class:    r.Class(),
			Detail:   c.Detail,
			NextStep: c.NextStep,
		})
	}
	return rendered, nil
}

// classifyCopySwapPreflight sorts an error out of preflight.CheckCopySwap
// into the refusal it stands for — with the prose behind it as detail — or
// returns the error when it is not a refusal: the preflight could not
// finish, and nothing has been decided about the table. A missing privilege
// is the same insufficient-privileges refusal the native path produces; a
// refused shape or environment carries the preflight's own cause under the
// class the cause declares. Both front doors fold the same classification,
// one into a verdict and one into a whole-plan refusal.
func classifyCopySwapPreflight(err error) (verdict.Refusal, string, error) {
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return insufficientPrivilegesRefusal(), privErr.Error(), nil
	}
	cause := preflight.CopySwapRefusalCauseOf(err)
	if cause == "" {
		return verdict.Refusal{}, "", err
	}
	r, ok := copySwapPreflightRefusal(cause)
	if !ok {
		return verdict.Refusal{}, "", fmt.Errorf("%w: copy-and-swap preflight refusal carries unclassified cause %q",
			executor.ErrInvariantViolation, cause)
	}
	return r, err.Error(), nil
}

// copySwapRunVerdict folds an error out of the Runner into Run's contract.
// A shadow refusal is a refused verdict carrying the shadow's own cause: the
// run never started, or stopped at a fact about the table or its catalog
// that the cause names and a plain retry does not change; when a
// blocked-writes run's fence still stands, the verdict says so, and when
// its row remains with no fence on the table, it says the table takes
// writes. Every other
// error is a failure with the error alongside,
// and the detail says what a rerun does: for a run the Runner abandoned on
// a data fault, nothing remains and the rerun starts from the beginning,
// which the verdict's Abandoned field says for automation; for every other
// stop the checkpoint row stays at its last save, and what the rerun does
// with it depends on the error and on which hold the run keeps on the
// source while it is stopped.
func copySwapRunVerdict(st statement.Statement, hold sourceHold, err error) (verdict.Verdict, error) {
	if cause := schemachange.RefusalCauseOf(err); cause != "" {
		r, ok := shadowRefusal(cause)
		if !ok {
			return verdict.Verdict{}, fmt.Errorf("%w: shadow refusal carries unclassified cause %q",
				executor.ErrInvariantViolation, cause)
		}
		if cause == schemachange.CauseResumeModeMismatch {
			// Run forecasts this refusal from the row before the route's
			// preflight; the Runner meets it here only when the row
			// changed between that reading and its own, so its phase is
			// not known, and a live run reads no fence after it stops,
			// so a stopped blocked-writes run's fence is claimed, the
			// claim that sends the operator to look.
			return modeMismatchVerdict(st, r, hold, true, 0), nil
		}
		v := refusedVerdict(st, r, err.Error())
		if standing, ok := errors.AsType[*schemachange.StandingRunError](err); ok {
			field, fieldErr := standingRunField(standing)
			if fieldErr != nil {
				return verdict.Verdict{}, fieldErr
			}
			v.StandingRun = field
		}
		switch cause {
		case schemachange.CauseResumeSlotBacklog:
			// The CLI operator acts on the flags, so the detail is built
			// from the slot's figures rather than the library's text.
			backlog, ok := errors.AsType[*schemachange.SlotBacklogError](err)
			if !ok {
				return verdict.Verdict{}, fmt.Errorf("%w: %s refusal carries no slot reading", executor.ErrInvariantViolation, cause)
			}
			v.Detail = slotBacklogRefusalDetail(qualified(st), backlog)
		case schemachange.CauseResumeSourceChanged:
			// The CLI operator acts on the commands, so the detail is
			// built from what the run leaves rather than the library's
			// text, which names the library's options.
			standing, ok := errors.AsType[*schemachange.StandingRunError](err)
			if !ok {
				return verdict.Verdict{}, fmt.Errorf("%w: %s refusal names nothing the run leaves", executor.ErrInvariantViolation, cause)
			}
			v.Detail = sourceChangedDetail(standing)
		case schemachange.CauseSchemaDrift, schemachange.CauseFidelityDrift,
			schemachange.CauseResumeRowMismatch, schemachange.CauseCopyConversionDrift, schemachange.CauseResumeSlotHeld:
			v.Detail = standingRefusalDetail(cause, err)
		case schemachange.CauseResumeTerminal:
			// The CLI operator ends the rollback window with SQL, not the
			// library's DropOldTable, so a refusal that names the retained
			// source is told the DROP TABLE the earlier run's verdict gave.
			if retained, ok := errors.AsType[*schemachange.RetainedSourceError](err); ok {
				v.Detail = retainedSourceRefusalDetail(retained)
			}
		}
		switch hold {
		case holdFence:
			// A refusal raised after the row was saved leaves the run's
			// fence standing (fenceAfterStop read it in the catalog), so
			// the table still refuses writes until the cause is acted on.
			v.WritesBlocked = true
			v.Detail += holdNote(cause, true)
		case holdRowOnly:
			// The row remains, but the catalog shows no fence on the
			// table: it was dropped and created again, or the fence was
			// dropped or disabled by hand.
			v.Detail += holdNote(cause, false)
		}
		return v, nil
	}
	code := copySwapFailureCode(err)
	v := verdict.Verdict{
		Outcome:       verdict.OutcomeFailed,
		Code:          string(code),
		Cause:         copySwapFailureCause(code, err),
		Statement:     st.SQL(),
		Table:         qualified(st),
		Detail:        "the copy-and-swap run stopped: " + err.Error() + "; " + copySwapStoppedRemedy(qualified(st), hold, err),
		WritesBlocked: hold == holdFence && !refusedAtHeldTableLock(err),
		Abandoned:     runAbandoned(err),
		Attempts:      cutoverAttempts(code, err),
	}
	if lag := slotLagStop(err); code == executor.CodeSlotLagExceeded && lag != nil {
		// The CLI operator acts on the flags and a caller on the figures,
		// so both are built from the slot's reading rather than the
		// library's text.
		v.Detail = slotLagStopDetail(lag, qualified(st), err)
		v.SlotLag = slotLagFields(lag)
	}
	return v, err
}

// runAbandoned reports whether the Runner discarded the stopped run — the
// shadow dropped, the hold released, the checkpoint row deleted — so that
// nothing remains for a rerun to resume or to start over. The Runner says so
// with *schemachange.AbandonedError; a data fault whose discard did not
// finish carries the fault without it.
func runAbandoned(err error) bool {
	var abandoned *schemachange.AbandonedError
	return errors.As(err, &abandoned)
}

// cutoverAttempts is how many swap attempts ran before the run gave up on
// the cutover's lock, read off the *schemachange.LockRetriesExhaustedError
// the swap returns once its CutoverLockAttempts are spent, whether the last
// attempt met a lingering holder, the server's lock timeout, or its
// deadlock refusal. It is zero for every other stop, and for a stop whose
// verdict code is not one of the two such a cutover carries, since an
// outranking code (a cancellation, a slot lag stop) says something else
// ended the run. A live run that a reader or writer outlasted in its wait
// before the cutover stopped on an *executor.LingeringHolderError with no
// swap attempt made, so it reports zero too, as a native step that never
// requested its lock does.
func cutoverAttempts(code executor.Code, err error) int {
	if code != executor.CodeBudgetLockExceeded && code != executor.CodeExecutionFailed {
		return 0
	}
	exhausted, ok := errors.AsType[*schemachange.LockRetriesExhaustedError](err)
	if !ok {
		return 0
	}
	return exhausted.Attempts
}

// isDivergence reports whether the run stopped because the shadow did not
// match the source (*checksum.DivergenceError).
func isDivergence(err error) bool {
	_, ok := errors.AsType[*checksum.DivergenceError](err)
	return ok
}

// stoppedBeforeTableLock reports whether the run stopped on a session that
// cannot read when it started (dbconn.ErrSessionStartHidden) before its
// table lock was taken: the lock session's own refusal, or the route's
// check of the pool. The same error from the swap's backend read comes
// after the copy, and the rolled-back cutover that carries it leaves the
// row and the hold the run made.
func stoppedBeforeTableLock(err error) bool {
	if !errors.Is(err, dbconn.ErrSessionStartHidden) {
		return false
	}
	return !errors.Is(err, schemachange.ErrCutoverRolledBack)
}

// refusedForHeldTableLock returns the refusal of a run that never took its
// table lock because another session holds it — a run in progress, a
// discard, a partitioned build, or a row security change on the table —
// which copySwapFailureCode reports as table-lock-held. A lock seen held by
// another backend after the run took its own is a breach, not this refusal.
func refusedForHeldTableLock(err error) (*dbconn.TableLockHeldError, bool) {
	if copySwapFailureCode(err) != executor.CodeTableLockHeld {
		return nil, false
	}
	return errors.AsType[*dbconn.TableLockHeldError](err)
}

// refusedAtHeldTableLock reports whether the run was refused at the table
// lock another session holds (refusedForHeldTableLock), before it built,
// fenced, or saved anything, so any fence or row on the table is that
// session's.
func refusedAtHeldTableLock(err error) bool {
	_, refused := refusedForHeldTableLock(err)
	return refused
}

// heldTableLockRemedy says what the operator does with a run refused
// because holder has the table lock: nothing was created or changed, and
// this run placed no write fence and saved no checkpoint row, so whatever
// stands on the table is the holder's, and the same statement runs again
// once the holder ends. The holder is named by its backend PID when the
// catalog reported one; the error text beside the remedy carries its
// application_name too.
func heldTableLockRemedy(holder dbconn.TableLockHolder) string {
	who := "the holder"
	if holder.PID != 0 {
		who = fmt.Sprintf("backend %d", holder.PID)
	}
	return "another session holds the table's lock, so the run was refused before it took the lock and nothing was created or changed: " +
		"this run placed no write fence and saved no checkpoint row, so whatever stands on the table is that session's; " +
		"run the same statement again once " + who + " has ended; when it is a session a stopped run left behind, " +
		"find it with pg-sprite status or in pg_stat_activity"
}

// copySwapStoppedRemedy says what the operator does with a stopped run.
// A session that cannot read when it started stops the run before its
// table lock is taken (stoppedBeforeTableLock), so nothing was created,
// saved, or held, and a rerun stops at the same place until the role is
// fixed; the detail says so whatever hold the run would have taken.
// A table lock another session holds refuses the run at the same point
// (refusedForHeldTableLock): this run created and changed nothing, and the
// detail names the holder to wait for rather than a row to resume from.
// A data fault from the server — a value the new type will not hold, a
// constraint the rows break — is one the Runner has already acted on: the
// next run would meet the same rows, so the Runner abandoned this one
// (*schemachange.AbandonedError), and nothing remains to resume or to
// start over; the detail says what was discarded and that the corrected
// statement runs from the beginning. Two kinds of stop a rerun cannot
// clear remain for the operator: a divergence, where the row stands in
// verifying and the next run verifies the same copy against the same
// source and diverges again; and a data fault whose abandon did not finish,
// where the row still stands as far as the discard got. Both have to be
// started over or abandoned, and the detail names table in both ways out:
// the restart acknowledgement (CopySwapOptions.Restart, `--restart
// SCHEMA.TABLE` on the CLI) discards what the stopped run left and runs
// the change from the start, and the discard (`pg-sprite discard
// SCHEMA.TABLE`, schemachange.Runner.Discard) drops the same and does not
// run the change. Both are offered whatever the row's phase: neither stop
// comes after a committed swap — a divergence stops the run before its
// swap, and a fault in the swap rolls it back — and the restart and the
// discard each read a cutover row's swap from the catalog and accept one
// that did not commit. Every other stop is resumed by running the
// statement again; a live run the slot-lag ceiling stopped because its
// slot retained too much WAL also names the ceiling to raise, since a
// resume under the same ceiling meets the same write rate; one it stopped
// because the stream fell behind names the ceiling to raise, the hand drop
// of the slot, the restart, and the discard, since the slot keeps the
// unconfirmed WAL over the ceiling and a resume under the same ceiling is
// refused before it starts; the error text already gives that account, so
// this detail carries only the flags and the slot to drop. A verdict coded
// slot-lag-exceeded replaces this detail with slotLagStopDetail, so those
// two accounts serve a slot lag stop carried beside a code that outranks it.
// In each case the detail names the hold the run keeps or kept on the
// source, since that is what the operator is paying for in the meantime:
// the write fence of a run that blocked writes, or the replication slot of
// a live run, which pins WAL on the server until it is dropped. A
// blocked-writes run that stopped before its fence went on left neither,
// and saved no row to resume from, so the detail says the table kept
// taking writes; one whose row remains but whose fence the catalog does
// not show on the source says the table takes writes until the run is
// resumed. The detail is written for the CLI operator and names CLI
// flags; a host routes on the returned error instead.
func copySwapStoppedRemedy(table string, hold sourceHold, err error) string {
	if held, ok := refusedForHeldTableLock(err); ok {
		return heldTableLockRemedy(held.Holder)
	}
	if stoppedBeforeTableLock(err) {
		return "the table lock was never taken, so nothing was created or changed; running the same statement again stops here again " +
			"until the connection logs in as the role it runs as, or that role is granted pg_read_all_stats, " +
			"which also lets it read every session's query text and statistics across the cluster"
	}
	if hold == holdNone {
		return "the run stopped before it fenced the source, so the table kept taking writes and no checkpoint row was saved; running the same statement again starts from the beginning"
	}
	kept := "its replication slot stays and pins WAL on the server"
	release := "drops the replication slot"
	released := "its replication slot is dropped"
	switch hold {
	case holdFence:
		kept = "the source stays fenced against writes"
		release = "takes the write fence off the source"
		released = "the write fence is off the source"
	case holdRowOnly:
		kept = "the source takes writes, since no write fence stands on it,"
		release = "takes off any write fence the source carries"
		released = "no write fence stands on the source"
	}
	if runAbandoned(err) {
		return "the server rejected the rows as the statement would shape them, so the run was abandoned: the shadow is dropped, " + released + ", and the checkpoint row is deleted; correct the data or the statement, then run it again, which starts from the beginning"
	}
	startOver := fmt.Sprintf("either correct the data or the statement and start the run over with the restart acknowledgement (--restart %s), which drops the shadow, %s, deletes the checkpoint row, and runs the change from the start, "+
		"or abandon the run without running the change with pg-sprite discard %s", table, release, table)
	if isDivergence(err) {
		return "the shadow did not match the source, so running the same statement again would verify the same copy and stop here again; " + startOver
	}
	if schemachange.IsDataFault(err) {
		return "the server rejected the rows as the statement would shape them and the run could not be abandoned, so running the same statement again would copy the same rows and stop here again; " + startOver
	}
	resume := "any checkpoint row it saved remains and " + kept + " until the same statement is run again, which resumes from the row"
	lag, ok := errors.AsType[*decode.SlotLagExceededError](err)
	if ok && lag.Cause.RetainsWAL() {
		return resume + "; when no open or prepared write transaction on the source holds the WAL back, the write rate is the cause, " +
			"so resume with a slot-lag ceiling above the WAL the slot retained (--slot-lag-ceiling SIZE); " + raisedCeilingOnDisk
	}
	if ok && lag.Cause == decode.SlotLagStreamBehind {
		return resume + "; the WAL the stream had not confirmed, more than the ceiling, stays in the slot, so a resume under the same ceiling is refused before it starts (resume-slot-backlog); " +
			slotBacklogRemedy(table)
	}
	return resume
}

// raisedCeilingOnDisk is how the resume's preflight counts a raised
// slot-lag ceiling against the volume.
const raisedCeilingOnDisk = "the resume counts that ceiling against --free-disk beside the shadow, less the shadow already built and the WAL the slot already retains, so pass the free space the volume has now"

// slotBacklogRemedy is what a live run on table whose slot holds more
// unconfirmed WAL than its ceiling needs to go on, or to be abandoned: the
// stream-behind stop that leaves such a slot and the resume-slot-backlog
// refusal that meets one both name it. Neither leaves a row in phase
// cutover — the stream is judged against the ceiling only before the
// cutover save, and a resume writes a cutover row whose swap rolled back
// back to catching_up before it reads the slot — so the discard is always
// offered.
func slotBacklogRemedy(table string) string {
	return "to resume, raise the slot-lag ceiling (--slot-lag-ceiling SIZE) with margin above the slot's unconfirmed WAL as pg_replication_slots reads it then, " +
		"since the stopped slot keeps adding to it; " + raisedCeilingOnDisk +
		"; or drop the slot by hand (pg_drop_replication_slot), which keeps the shadow and the checkpoint row, so the next run reconciles with a fresh slot instead of copying everything again" +
		fmt.Sprintf("; or start the run over with the restart acknowledgement (--restart %s), which drops the shadow, drops the replication slot"+
			", deletes the checkpoint row, and runs the change from the start, checked against --free-disk as a fresh run"+
			"; or abandon the run without running the change with pg-sprite discard %s, which drops the shadow, the replication slot, and the checkpoint row", table, table)
}

// slotBacklogRefusalDetail is the CLI's account of a resume on table
// refused for its slot's backlog: the slot's figures, what the refusal
// left, the flags that let a resume go on, and the discard that abandons
// the run.
func slotBacklogRefusalDetail(table string, backlog *schemachange.SlotBacklogError) string {
	return fmt.Sprintf("slot %s holds %d bytes of WAL its stream has not confirmed, over the %d-byte slot-lag ceiling, "+
		"so the resume was refused before its stream opened: no shadow row was cleared or copied and the slot confirmed nothing; "+
		"the checkpoint row remains and its replication slot stays and pins WAL on the server: ",
		backlog.Slot, backlog.Unconfirmed, backlog.Ceiling) + slotBacklogRemedy(table)
}

// copySwapFailureCode names the executor outcome code for an error out of
// the Runner. The Runner's errors are not the executor's, so the
// conditions the codes already name are matched on their own sentinels and
// predicates — a data fault whether or not its abandon finished, since the
// code names what the operator corrects, not what was left behind, and a
// slot over its lag ceiling; the rest is an execution failure. The order
// is the precedence when the Runner joins a capture's stop with the fill's
// (a slot lag stop beside a data fault or a breach in the copy) or the
// catch-up carries one beside the caller's cancellation: the cancellation,
// the breach, the fault, and a divergence each outrank the slot lag stop. A
// divergence is an execution failure whose remedy is a restart, so a slot
// lag code beside it would invite a resume that verifies the same copy.
// A table lock another session holds is table-lock-held through
// executor.OutcomeCode only when no breach rides with it: the Runner's
// working transactions report the lock seen held by another backend as
// their own invariant violation, so only the Runner's refused acquisition
// reaches the code. A step that waited out its lock_timeout, the cutover's
// last attempt included, is budget-lock-exceeded, as a native step's lock
// wait is (runnerOutcomeCode); it outranks only the fallback.
func copySwapFailureCode(err error) executor.Code {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return executor.CodeCancelledByCaller
	case errors.Is(err, schemachange.ErrInvariantViolation):
		return executor.CodeInvariantViolation
	case errors.Is(err, checkpoint.ErrInvariantViolation):
		// The store's own breach, such as a save whose transaction saw the
		// table lock held by another backend: it outranks whatever lock
		// error it carries, which names a run that took its lock and then
		// lost the table, not one refused before it.
		return executor.CodeInvariantViolation
	case schemachange.IsDataFault(err):
		return executor.CodeDataFault
	case isDivergence(err):
		return executor.CodeExecutionFailed
	case errors.Is(err, decode.ErrSlotLagCeiling):
		return executor.CodeSlotLagExceeded
	default:
		return runnerOutcomeCode(err)
	}
}

// runnerOutcomeCode is the code of a Runner error none of the
// copy-and-swap conditions above claims: executor.OutcomeCode's, except
// that a lock wait the server cut off at lock_timeout, which the executor
// leaves to its execution-failed fallback because its own steps type that
// wait before returning it, is budget-lock-exceeded. Every typed code the
// executor names outranks it.
func runnerOutcomeCode(err error) executor.Code {
	code := executor.OutcomeCode(err)
	if code != executor.CodeExecutionFailed {
		return code
	}
	if waitedOutLockTimeout(err) {
		return executor.CodeBudgetLockExceeded
	}
	return code
}

// sqlstateLockNotAvailable is the SQLSTATE PostgreSQL raises when a lock
// request waits out lock_timeout.
const sqlstateLockNotAvailable = "55P03"

// waitedOutLockTimeout reports whether the run stopped because a step's
// lock request waited out lock_timeout behind another session: the
// server's 55P03 from the shadow build, the write fence, a copy,
// verification, or flush transaction, the old-table drop, or the
// cutover's last attempt inside its *schemachange.LockRetriesExhaustedError.
// A native step reports the same wait as an *executor.BudgetError on the
// lock; the Runner returns the server's error as it stands. A deadlock
// (40P01) and a statement timeout (57014) are not lock budget stops.
func waitedOutLockTimeout(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == sqlstateLockNotAvailable
}

// copySwapFailureCause is the typed cause that narrows a failed verdict's
// code: under slot-lag-exceeded, the measure that crossed the ceiling, read
// off the *decode.SlotLagExceededError; empty for every other code.
func copySwapFailureCause(code executor.Code, err error) verdict.Cause {
	if code != executor.CodeSlotLagExceeded {
		return verdict.CauseNone
	}
	lag, ok := errors.AsType[*decode.SlotLagExceededError](err)
	if !ok {
		// The ceiling's sentinel without the typed error carries no
		// measure; the code still names the stop.
		return verdict.CauseNone
	}
	switch lag.Cause {
	case decode.SlotLagStreamBehind:
		return verdict.CauseSlotLagStreamBehind
	case decode.SlotLagWALRetained:
		return verdict.CauseSlotLagWALRetained
	case decode.SlotLagWALRetainedHardLimit:
		return verdict.CauseSlotLagWALRetainedHardLimit
	default:
		// A measure this build does not name carries the code alone, as
		// decode asks of a caller that switches on the cause; Detail still
		// names the measure.
		return verdict.CauseNone
	}
}

// copySwapNotEnabledDetail is the prose behind the closed route, shared by
// both front doors so an operator reads one explanation whichever door
// refused: what the route is, why it is closed, and how to open it on the
// CLI.
const copySwapNotEnabledDetail = "copy-and-swap is in preview and not enabled for this run: " +
	"the change needs a shadow-table copy and cutover, which runs only when the policy opts in " +
	"(migrate --copy-and-swap on the CLI, with --free-disk SIZE naming the free space on the table's volume, which the route's preflight checks; " +
	"Options.CopySwap.Enabled in the library); nothing was executed"

// routesToClosedCopySwap reports whether a routed statement would run
// through copy-and-swap under opts while the policy keeps the route closed:
// the router sends it to the route, no acknowledged override (Options.Force)
// takes it off the route, and CopySwapOptions.Enabled is unset.
func routesToClosedCopySwap(rs router.Statement, opts Options) bool {
	if rs.Disposition != router.DispositionExecute || rs.Backend != router.BackendCopyAndSwap {
		return false
	}
	if opts.Force != "" {
		return false
	}
	return !opts.CopySwap.Enabled
}

// refusesClosedCopySwap reports whether [Run] refuses a routed statement
// because the copy-and-swap route it would take is closed under opts:
// either the router sends it there (routesToClosedCopySwap), or it
// resumes a copy-and-swap run stopped on its table, which goes back to the
// route however it routes now, and the route is not enabled. It is the
// one gate Run and the dry run's [AdmitCopySwapRoute] both ask, so the two
// cannot disagree on whether a statement runs. A statement the online
// partitioned retype runs (runsPartitionedRetype) never reaches the route.
func refusesClosedCopySwap(rs router.Statement, resumes bool, opts Options) bool {
	if runsPartitionedRetype(rs, resumes, opts) {
		return false
	}
	if routesToClosedCopySwap(rs, opts) {
		return true
	}
	if resumes {
		return !opts.CopySwap.Enabled
	}
	return false
}

// copySwapNotEnabledVerdict is the refusal for a statement that routes to
// copy-and-swap while the policy keeps the route closed.
func copySwapNotEnabledVerdict(st statement.Statement) verdict.Verdict {
	return refusedVerdict(st, copySwapNotEnabledRefusal(), copySwapNotEnabledDetail)
}

// refusedVerdict is the refused verdict for st under r, with detail as the
// prose behind the cause.
func refusedVerdict(st statement.Statement, r verdict.Refusal, detail string) verdict.Verdict {
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    detail,
	}.WithRefusal(r)
}

// copySwapDetail renders what the run proved, for the human reading the
// verdict: how much the verification pass covered, whether the retained
// source is gone or, when kept, the name it bears and the statement that
// drops it, whether the run had to reconcile a lost slot first, and
// — since the outcome's exit code stands for online-safe execution — that
// a quiesced run fenced the source's writes for its length.
func copySwapDetail(result schemachange.Result, quiesced bool) string {
	s := fmt.Sprintf("verified %d rows in %d chunks", result.Verification.Rows, result.Verification.Chunks)
	if result.FinishedEarlierSwap {
		s = "finished the swap an earlier run committed; nothing was copied or verified by this run"
	}
	if result.Verification.Settled > 0 {
		s += fmt.Sprintf(" (%d settled against the stream)", result.Verification.Settled)
	}
	if result.CarriedCompare.Keys > 0 {
		s += fmt.Sprintf("; compared %d still-changing keys under the swap lock in %s", result.CarriedCompare.Keys, result.CarriedCompare.Elapsed)
	}
	if result.OldTableDropped {
		s += "; the retained source is dropped"
	} else if old := retainedTable(result); old != "" {
		s += fmt.Sprintf("; the retained source is kept as %s; %s", old, retainedTableRemedy(old))
	} else {
		s += "; the retained source is kept under its _old name"
	}
	if result.Reconciled {
		s += "; the run reconciled a lost replication slot before catching up"
	}
	if quiesced {
		s += "; writes to the table were blocked for the length of the run"
	}
	return s
}

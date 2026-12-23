package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// CheckCopySwapAcknowledgements is the dry run's reading of the errors
// [Run] returns for the copy-and-swap acknowledgements in opts before it
// gates the statement: a restart or block-writes acknowledgement that does
// not name st's resolved target is an [AcknowledgementMismatchError], and a
// restart acknowledgement on a statement the copy-and-swap backend would not
// execute — rs, st's routed statement, goes elsewhere and st resumes no run
// stopped on schema.table — is the error Run returns for it. None of them is
// a refusal, so a dry run that meets one ends where the run ends: in the
// error, with nothing executed. Call it once st is routed and before its
// first gate, as Run checks the acknowledgements before any gate refuses.
// stopped is the [StoppedRun] of the resolved target schema.table.
//
// Run sends an index rename, an enum value add, an enum type create, and
// the CREATE TABLE ... PARTITION OF of an online partition create to their
// own executors before it resolves a target or reads these
// acknowledgements, and each executor refuses them as not applying to it.
// For those statements the error is that executor's, whatever table the
// acknowledgement names: [ErrIndexRenameAcknowledgement],
// [ErrEnumValueAcknowledgement], or [ErrCreatePartitionAcknowledgement].
// It is returned before any database access, as is the mismatch error. A
// CREATE TABLE ... PARTITION OF that Run's gate refuses, such as one whose
// partition is not schema-qualified, never reaches its executor, so the
// check returns nil for it and leaves the outcome to that gate's refusal.
//
// Only the copy-and-swap acknowledgements are checked here. With neither
// set, the check returns nil, and a force, allow-destructive, or
// accept-default-write-window acknowledgement is left to its own check
// ([RejectOwnExecutorAcks], [AdmitAllowDestructiveAck],
// [AdmitAcceptDefaultWriteWindow]).
func CheckCopySwapAcknowledgements(st statement.Statement, stopped StoppedRun, rs router.Statement, opts Options) error {
	schema := stopped.schema
	if opts.CopySwap.Restart == "" && opts.CopySwap.BlockWrites == "" {
		return nil
	}
	if ownExecutor, err := rejectOwnExecutorAcks(st, opts); ownExecutor {
		return err
	}
	target, err := resolveAdmissionTarget(st, schema, "check copy-and-swap acknowledgements")
	if err != nil {
		return err
	}
	if opts.CopySwap.Restart != "" {
		if err := checkRestartAck(target, opts.CopySwap.Restart); err != nil {
			return err
		}
	}
	if opts.CopySwap.BlockWrites != "" {
		if err := checkBlockWritesAck(target, opts.CopySwap.BlockWrites); err != nil {
			return err
		}
	}
	if opts.CopySwap.Restart == "" {
		return nil
	}
	run, err := stopped.forStatement(st)
	if err != nil {
		return err
	}
	if run.resumedBy(st) {
		return nil
	}
	return checkRestartRoute(target, rs)
}

// RejectOwnExecutorAcks returns the error [Run] returns for opts'
// acknowledgements when it hands st to its own executor before reading any
// table: [ErrIndexRenameAcknowledgement] for an index rename,
// [ErrEnumValueAcknowledgement] for an enum value add or enum type create,
// and [ErrCreatePartitionAcknowledgement] for the CREATE TABLE ... PARTITION
// OF of an online partition create. It reads nothing, so a dry run calls it
// before it reads the index or type the statement names, as the apply
// rejects the acknowledgement before it looks for either. Any other
// statement, and a partition create Run's gate refuses, passes.
func RejectOwnExecutorAcks(st statement.Statement, opts Options) error {
	_, err := rejectOwnExecutorAcks(st, opts)
	return err
}

// rejectOwnExecutorAcks reports whether [Run] sends st to its own executor
// before it reads the table acknowledgements and, when it does, returns the
// error that executor's acknowledgement check returns for opts.
func rejectOwnExecutorAcks(st statement.Statement, opts Options) (bool, error) {
	switch st.Kind() {
	case statement.KindRenameIndex:
		return true, rejectIndexRenameAcks(opts)
	case statement.KindAddEnumValue, statement.KindCreateEnumType, statement.KindCreateSequence, statement.KindCreateExtension:
		return true, RejectTypeStatementAcks(st, opts)
	case statement.KindCreateTable:
		// Only a PARTITION OF the online create takes reaches its executor.
		// Run's gate refuses any other CREATE TABLE first, and so does it a
		// partition create in a form the online create does not take, such
		// as an unqualified partition: that refusal, not an acknowledgement
		// error, is where Run ends.
		if _, refused, handled := gateCreatePartition(st); handled {
			if refused {
				return true, nil
			}
			return true, rejectCreatePartitionAcks(opts)
		}
	}
	return false, nil
}

// AdmitCopySwapPreflight is the dry run's reading of the copy-and-swap
// route's checks before it writes anything, for a statement the route would
// run under opts: rs, st's routed statement, goes to the copy-and-swap
// backend, or st resumes a run stopped on schema.table. It returns the
// refusal verdict [Run] ends in when one of them refuses: the closed
// route's, when opts keep it closed; the resume-mode-mismatch refusal of a
// resume in the other mode than the stopped run's; and the route's
// preflight — privileges, the table's shape, logical decoding for a live
// run, and disk headroom against opts.CopySwap.FreeDiskBytes beside the
// slot lag ceiling — run with the environment and start (a resume or, under
// the restart acknowledgement, a fresh start) the run's options give it.
// The resume and mode decisions and the disk headroom of a resume all
// answer from read: the measure of what the stopped run already holds
// counts the shadow and slot of the row read records, so a row that
// finishes or is discarded after that read cannot make the preflight ask
// a statement it forecasts as a resume for a fresh run's disk. Once the
// preflight passes, it forecasts the two refusals the run makes from the
// table's checkpoint row under its lock (see
// [schemachange.ForecastRowRefusal]): a restart over a swap that
// committed, and a fresh start over a done row whose retained source still
// stands. That forecast reads the row again, terminal phases included,
// and only under the restart or replace-done acknowledgement, where the
// start is not a resume. The run reads the row again under the table's
// lock and decides there.
// The preflight writes nothing (ST-6); a resume's measure of what the
// stopped run already holds locks the leftover shadow for its size read
// and so waits out a concurrent DDL on it.
//
// It claims nothing the run checks only on its own connections: whether
// opts.CopySwap.Connection reaches the pool's database, whether the pool's
// sessions can read when they started, and whether the pool is large
// enough are the run's, and so is everything the run decides under the
// table's lock. The free disk is the operator's reading, and the run checks
// it again. Call it once [AdmitCopySwapRoute] admits st, with the same
// [StoppedRun] read of the resolved target schema.table. schema, the
// verdict, and the error mean what they mean for [AdmitRoutedSteps]; the
// boolean is true when it refuses.
func AdmitCopySwapPreflight(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, read StoppedRun,
	rs router.Statement, opts Options) (verdict.Verdict, bool, error) {
	schema := read.schema
	stopped, err := read.forStatement(st)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	resumes := stopped.resumedBy(st)
	if !runsCopySwap(rs, resumes, opts) {
		return verdict.Verdict{}, false, nil
	}
	target, err := resolveAdmissionTarget(st, schema, "admit copy-and-swap preflight")
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	if !opts.CopySwap.Enabled {
		return closedCopySwapVerdict(target, rs, resumes, opts), true, nil
	}
	if resumes {
		if v, refused, err := refuseOtherModeRun(target, stopped, opts); refused || err != nil {
			return v, refused, err
		}
	}
	_, err = checkCopySwap(ctx, pool, stopped, target.Schema(), target.Table(), opts.CopySwap)
	if err != nil {
		v, err := copySwapRunPreflightVerdict(ctx, pool, target, opts.CopySwap, err)
		if err != nil {
			return verdict.Verdict{}, false, err
		}
		return v, true, nil
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	// The run then reads the row under the table's lock and refuses a
	// restart over a swap that committed and a fresh start over a done
	// row whose retained source still stands; the dry run forecasts both
	// from the same reads, unlocked.
	rowErr := schemachange.ForecastRowRefusal(ctx, pool, store, target.Schema(), target.Table(), opts.CopySwap.runOptions(opts.logger()))
	if schemachange.RefusalCauseOf(rowErr) == "" {
		return verdict.Verdict{}, false, rowErr
	}
	v, err := copySwapRunVerdict(target, holdNone, rowErr)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	return v, true, nil
}

// runsCopySwap reports whether [Run] hands st to the copy-and-swap route:
// it resumes a stopped run, or rs routes it to the copy-and-swap backend
// and no force acknowledgement sends it down the native attempt instead,
// nor does the online partitioned retype run it (runsPartitionedRetype).
func runsCopySwap(rs router.Statement, resumes bool, opts Options) bool {
	if resumes {
		return true
	}
	if runsPartitionedRetype(rs, resumes, opts) {
		return false
	}
	if opts.Force != "" {
		return false
	}
	return rs.Disposition == router.DispositionExecute && rs.Backend == router.BackendCopyAndSwap
}

// resolveAdmissionTarget is st with its table in schema when st named it
// unqualified, as [Run]'s target resolution leaves it; op names the caller
// in the error for an unqualified st with no schema.
func resolveAdmissionTarget(st statement.Statement, schema, op string) (statement.Statement, error) {
	if st.Schema() != "" || st.Table() == "" {
		return st, nil
	}
	if schema == "" {
		return statement.Statement{}, fmt.Errorf("%s for %s: %w", op, st.Table(), errAdmissionSchemaUnknown)
	}
	return resolveForVerdict(st, schema)
}

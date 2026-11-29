package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// sourceHold is what a copy-and-swap run holds on its source while it is
// stopped short of done, and so what its verdict says the operator is
// paying for until the run is resumed or started over.
type sourceHold int

const (
	// holdSlot is a live run's replication slot, which pins WAL on the
	// server until it is dropped.
	holdSlot sourceHold = iota
	// holdFence is the write fence of a run that blocked the table's
	// writes: every write is refused with SQLSTATE 55006 while it stands.
	holdFence
	// holdNone is a blocked-writes run that stopped before its fence went
	// on: the table kept taking writes and nothing stands on it.
	holdNone
)

// fenceAfterStop reports the hold a blocked-writes run that stopped short
// of done left on the source. It reads what the engine guarantees rather
// than the mode the run was asked for, so a run that failed before it
// fenced the table does not report the table as offline:
//
//   - a run abandoned on a data fault had its fence on, since the copy it
//     abandoned runs behind the fence; the abandon has taken it off again;
//   - a checkpoint row for the table means its fence stands: a fresh run
//     fences the source before it writes the row and takes the fence back
//     off when the row does not land, and a resumed run stands on a row
//     whose fence the stopped run left;
//   - no row means the run stopped before its fence went on.
//
// The read outlives the caller's context, since a cancelled run is a usual
// stop, but is bounded. When it fails, the hold is reported as the fence,
// the claim that sends the operator to look rather than one that tells
// them the table is untouched, and the read's error joins the run's.
func fenceAfterStop(ctx context.Context, store *checkpoint.Store, st statement.Statement, runErr error) (sourceHold, error) {
	if runAbandoned(runErr) {
		return holdFence, runErr
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout)
	defer cancel()
	_, err := store.Inspect(readCtx, st.Schema(), st.Table())
	switch {
	case err == nil:
		return holdFence, runErr
	case errors.Is(err, checkpoint.ErrNotFound), errors.Is(err, checkpoint.ErrTableMissing):
		return holdNone, runErr
	default:
		return holdFence, errors.Join(runErr, fmt.Errorf("read whether the stopped run fenced %s: %w", qualified(st), err))
	}
}

// refuseOtherModeRun forecasts, from the stopped run's row read without
// the table's lock, the Runner's resume-mode-mismatch refusal of a run of
// the stopped statement made in the other mode, so that it answers ahead
// of the route's environment preflight: a stopped blocked-writes run met
// on a server without logical decoding is answered with its way out, not
// with the setting the live route needs. The Runner judges the row again
// under the lock. A restart discards the stopped run whatever its mode,
// so none is refused under one; a row that is neither kind is left for
// the Runner to refuse as resume-row-decoding.
func refuseOtherModeRun(st statement.Statement, s stoppedRun, opts Options) (verdict.Verdict, bool, error) {
	if opts.CopySwap.Restart != "" {
		return verdict.Verdict{}, false, nil
	}
	hold, otherMode := holdSlot, s.stoppedBlockingWrites()
	if opts.CopySwap.BlockWrites != "" {
		hold, otherMode = holdFence, s.stoppedLive()
	}
	if !otherMode {
		return verdict.Verdict{}, false, nil
	}
	r, ok := shadowRefusal(schemachange.CauseResumeModeMismatch)
	if !ok {
		return verdict.Verdict{}, false, fmt.Errorf("%w: shadow refusal carries unclassified cause %q",
			executor.ErrInvariantViolation, schemachange.CauseResumeModeMismatch)
	}
	return modeMismatchVerdict(st, r, hold, s.cp.Phase), true, nil
}

// modeMismatchVerdict is the refusal of a run that found a stopped run of
// the same statement on its table made in the other mode
// (schemachange.CauseResumeModeMismatch). The refusal writes nothing, so
// the stopped run's hold stands as it was, and hold — the hold this run
// would take on — says which mode the stopped run was in: a live run
// (holdSlot) met a run that blocked writes, whose fence still refuses
// every write, and a blocked-writes run met a live run, whose slot still
// pins WAL. The detail is written for the CLI operator, with the
// library's option beside each flag, and names the ways out: the
// statement run in the stopped run's mode finishes it, through migrate
// --alter since desired-state execution takes no block-writes
// acknowledgement, and discard abandons it. A row in phase cutover
// (phase, zero when unknown) may record a swap that committed, which a
// discard refuses, so only the finish is offered for it, and the fence
// then stands on the source or, after a committed swap, on its retained
// copy.
func modeMismatchVerdict(st statement.Statement, r verdict.Refusal, hold sourceHold, phase checkpoint.Phase) verdict.Verdict {
	table := qualified(st)
	pastSwap := phase == checkpoint.PhaseCutover
	if hold == holdSlot {
		abandon := fmt.Sprintf(", or abandon it with pg-sprite discard %s (schemachange.Runner.Discard)", table)
		fenced := "the source stays fenced"
		if pastSwap {
			abandon = "; its swap may already have committed, which a discard does not undo, so finishing it is the way out"
			fenced = "the source, or after a committed swap its retained copy, stays fenced"
		}
		v := refusedVerdict(st, r, fmt.Sprintf("a copy-and-swap run of this statement on %s stopped with the table's writes blocked, "+
			"and this run would stream writes through a replication slot instead, so it cannot continue that run; "+
			"finish the stopped run by running this statement with migrate --alter, --copy-and-swap, and --block-writes %s "+
			"(migrate.Run with CopySwapOptions.BlockWrites; desired-state execution takes no block-writes acknowledgement)%s; "+
			"until then %s and every write to it fails with SQLSTATE %s; nothing was executed",
			table, table, abandon, fenced, schemachange.WriteFenceSQLState))
		v.WritesBlocked = true
		return v
	}
	abandon := fmt.Sprintf(", or abandon it with pg-sprite discard %s (schemachange.Runner.Discard)", table)
	if pastSwap {
		abandon = "; its swap may already have committed, which a discard does not undo, so finishing it is the way out"
	}
	return refusedVerdict(st, r, fmt.Sprintf("a copy-and-swap run of this statement on %s stopped while streaming the table's writes through a replication slot, "+
		"and this run would block writes instead, so it cannot continue that run; "+
		"finish the stopped run by running the same command again without --block-writes (CopySwapOptions.BlockWrites empty)%s; "+
		"until then its replication slot stays and pins WAL on the server; nothing was executed",
		table, abandon))
}

// ErrBlockWritesNotSupported is returned by [RunDesired] when
// Options.CopySwap.BlockWrites is set. The acknowledgement names a table,
// but on the declarative front door the derived plan, not the operator,
// decides which statements take copy-and-swap and so how many fenced copies
// refuse the table's writes and for how long; a value left on an embedder's
// configuration would take the table offline for every later plan. Offline
// mode belongs on the imperative front door, one statement the operator
// wrote at a time.
var ErrBlockWritesNotSupported = errors.New(
	"the block-writes acknowledgement applies to the imperative front door only; desired-state execution never takes a table offline for writes")

// ErrBlockWritesMismatch means the block-writes acknowledgement named a
// table other than the statement's resolved target. Nothing has executed.
// The error is an [AcknowledgementMismatchError] carrying both tables.
var ErrBlockWritesMismatch = errors.New("the block-writes acknowledgement must name the resolved target table")

// checkBlockWritesAck confirms that the block-writes acknowledgement names the
// resolved target table, exactly as the force and restart acknowledgements
// must. A block-writes run refuses every write to the table for its whole
// length, so a typed table name is what stops the declaration from being
// left on a script and taking the next table offline by accident.
func checkBlockWritesAck(st statement.Statement, ack string) error {
	if ack == qualified(st) {
		return nil
	}
	return ackBlockWrites.mismatch(qualified(st), ack)
}

// auditBlockWrites records, before the fence goes on, that the operator took
// the table offline for writes. The record is warn-level and
// unconditional, as the force and restart audits are: an audit trail must
// not depend on diagnostics being enabled.
func auditBlockWrites(audit *slog.Logger, st statement.Statement) {
	audit.Warn("block-writes run acknowledged; every write to the table will be refused until the swap, and after a stop or crash until the run is finished or discarded",
		"table", qualified(st),
		"sqlstate", schemachange.WriteFenceSQLState)
}

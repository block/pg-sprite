package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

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
	// holdRowOnly is a blocked-writes run whose checkpoint row remains but
	// whose fence the catalog does not show standing on the source — the
	// table was dropped and created again, or the fence was dropped or
	// disabled by hand — so the table takes writes.
	holdRowOnly
)

// fenceAfterStop reports the hold a blocked-writes run that stopped short
// of done left on the source. It reads what the catalog shows rather than
// the mode the run was asked for, so a run that failed before it fenced
// the table, or whose fence no longer stands, does not report the table as
// offline:
//
//   - a run abandoned on a data fault had its fence on, since the copy it
//     abandoned runs behind the fence; the abandon has taken it off again;
//   - no checkpoint row means the run stopped before its fence went on: a
//     fresh run fences the source before it writes the row and takes the
//     fence back off when the row does not land. That take-off can fail,
//     and a row deleted by hand leaves its fence, so the catalog is read
//     here too (unrecordedFenceHold);
//   - a row means the run reached its fence, which stands when the catalog
//     shows it on the table (stoppedFenceStands), and otherwise the row
//     remains on a table that takes writes.
//
// The reads outlive the caller's context, since a cancelled run is a usual
// stop, but are bounded. When one fails, the hold is reported as the
// fence, the claim that sends the operator to look rather than one that
// tells them the table is untouched, and the read's error joins the run's.
func fenceAfterStop(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, st statement.Statement, runErr error) (sourceHold, error) {
	if runAbandoned(runErr) {
		return holdFence, runErr
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout)
	defer cancel()
	cp, err := store.Inspect(readCtx, st.Schema(), st.Table())
	switch {
	case errors.Is(err, checkpoint.ErrNotFound), errors.Is(err, checkpoint.ErrTableMissing):
		return unrecordedFenceHold(readCtx, pool, st, runErr)
	case err != nil:
		return holdFence, errors.Join(runErr, fmt.Errorf("read whether the stopped run fenced %s: %w", qualified(st), err))
	}
	fenced, err := stoppedFenceStands(readCtx, pool, st.Schema(), st.Table(), cp.Phase)
	if err != nil {
		return holdFence, errors.Join(runErr, err)
	}
	if !fenced {
		return holdRowOnly, runErr
	}
	return holdFence, runErr
}

// unrecordedFenceHold is the hold of a blocked-writes run that found no
// checkpoint row after its stop: none, unless the catalog shows a fence
// standing on the source with no row behind it, which every write to the
// table meets until a restart takes it off.
func unrecordedFenceHold(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, runErr error) (sourceHold, error) {
	fenced, err := stoppedFenceStands(ctx, pool, st.Schema(), st.Table(), checkpoint.PhaseCopying)
	if err != nil {
		return holdFence, errors.Join(runErr, err)
	}
	if fenced {
		return holdFence, runErr
	}
	return holdNone, runErr
}

// stoppedFenceStands reports whether the write fence of a run stopped on
// schema.table in phase stands, read from the catalog without the table's
// lock. Before its swap the fence stands on the source; a swap commits in
// phase cutover and carries the fence to the retained copy, so for a
// cutover row the retained copy's fence counts too.
func stoppedFenceStands(ctx context.Context, pool *pgxpool.Pool, schema, table string, phase checkpoint.Phase) (bool, error) {
	fenced, err := schemachange.WriteFenceStands(ctx, pool, schema, table)
	if err != nil {
		return false, fmt.Errorf("read whether the stopped run's write fence stands on %s.%s: %w", schema, table, err)
	}
	if fenced || phase != checkpoint.PhaseCutover {
		return fenced, nil
	}
	old := schemachange.OldName(schema, table)
	if fenced, err = schemachange.WriteFenceStands(ctx, pool, schema, old); err != nil {
		return false, fmt.Errorf("read whether the stopped run's write fence stands on %s.%s: %w", schema, old, err)
	}
	return fenced, nil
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
	return modeMismatchVerdict(st, r, hold, s.fenced, s.cp.Phase), true, nil
}

// modeMismatchVerdict is the refusal of a run that found a stopped run of
// the same statement on its table made in the other mode
// (schemachange.CauseResumeModeMismatch). The refusal writes nothing, so
// the stopped run's hold stands as it was, and hold — the hold this run
// would take on — says which mode the stopped run was in: a live run
// (holdSlot) met a run that blocked writes, whose fence refuses every
// write while it stands — fenced, read from the catalog, says whether it
// does — and a blocked-writes run met a live run, whose slot still pins
// WAL. The detail is written for the CLI operator, with the library's
// option beside each flag, and names the ways out: the statement run in
// the stopped run's mode finishes it, through migrate --alter since
// desired-state execution takes no block-writes acknowledgement, and
// discard abandons it. A row in phase cutover (phase, zero when unknown)
// may record a swap that committed, which a discard refuses, so only the
// finish is offered for it, and the fence then stands on the source or,
// after a committed swap, on its retained copy.
func modeMismatchVerdict(st statement.Statement, r verdict.Refusal, hold sourceHold, fenced bool, phase checkpoint.Phase) verdict.Verdict {
	table := qualified(st)
	pastSwap := phase == checkpoint.PhaseCutover
	if hold == holdSlot {
		abandon := fmt.Sprintf(", or abandon it with pg-sprite discard %s (schemachange.Runner.Discard)", table)
		if pastSwap {
			abandon = "; its swap may already have committed, which a discard does not undo, so finishing it is the way out"
		}
		v := refusedVerdict(st, r, fmt.Sprintf("a copy-and-swap run of this statement on %s stopped with the table's writes blocked, "+
			"and this run would stream writes through a replication slot instead, so it cannot continue that run; "+
			"finish the stopped run by running this statement with migrate --alter, --copy-and-swap, and --block-writes %s "+
			"(migrate.Run with CopySwapOptions.BlockWrites; desired-state execution takes no block-writes acknowledgement)%s; "+
			"%s; nothing was executed",
			table, table, abandon, stoppedFenceClause(fenced, pastSwap)))
		v.WritesBlocked = fenced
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

// stoppedFenceClause says what a stopped blocked-writes run's fence does
// to the table until the run is finished or discarded: fenced, read from
// the catalog, says whether the fence stands, and pastSwap that the row is
// in phase cutover, whose swap may have carried the fence to the retained
// copy.
func stoppedFenceClause(fenced, pastSwap bool) string {
	if !fenced {
		where := "the source"
		if pastSwap {
			where = "the source or its retained copy"
		}
		return "the checkpoint row remains, but no write fence stands on " + where + ", so the table takes writes meanwhile"
	}
	where := "the source stays fenced"
	if pastSwap {
		where = "the source, or after a committed swap its retained copy, stays fenced"
	}
	return fmt.Sprintf("until then %s and every application write to it fails with SQLSTATE %s", where, schemachange.WriteFenceSQLState)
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

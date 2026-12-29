package schemachange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SQLSTATE codes that mean the connection ended without an answer to the
// statement in flight: the server terminated this backend, crashed, or
// reported a connection exception. These leave the swap's outcome unknown
// until the catalog is inspected (LK-4).
const (
	codeAdminShutdown        = "57P01"
	codeCrashShutdown        = "57P02"
	classConnectionException = "08"
)

// connectionEndedCode reports whether a SQLSTATE says the connection ended
// rather than answering the statement in flight.
func connectionEndedCode(code string) bool {
	return code == codeAdminShutdown || code == codeCrashShutdown || strings.HasPrefix(code, classConnectionException)
}

// rolledBack marks a failure whose attempt is known to have left the
// source live.
func rolledBack(err error) error {
	return fmt.Errorf("%w: %w", ErrCutoverRolledBack, err)
}

// resolveUnknownOutcome learns what became of an attempt the client stopped
// hearing from (LK-4). The attempt's backend may still be deciding — inside
// COMMIT behind a synchronous standby or a deferred trigger — so it is
// first followed to its exit, under a context the caller's cancellation no
// longer governs: the answer is owed whatever cut the attempt short. Then
// a fresh connection reads the catalog the way InspectSwapped does: the
// shadow bearing the source name means the swap committed and is the
// success it was, its proof re-derived from what the swap left behind; the
// source still bearing it means the attempt rolled back; a name borne by
// neither relation, or a backend that outlives its own timeouts, is
// refused. A committed swap keeps carried, the compare the lost attempt
// ran under its lock, which the catalog cannot re-derive.
func resolveUnknownOutcome(ctx context.Context, pool *pgxpool.Pool, ready CutoverReady, backend swapBackend, attempt int, carried CarriedCompare, lost error, opts CutoverOptions) (SwappedTable, error) {
	ctx = context.WithoutCancel(ctx)
	schema, source := ready.built.Schema(), ready.built.SourceTable()
	if backend.pid == 0 {
		// The attempt ended before its transaction ran a statement, so
		// there is nothing on the server to follow or to read.
		return SwappedTable{}, rolledBack(fmt.Errorf("cutover of %s.%s ended before its transaction began: %w", schema, source, lost))
	}
	if err := awaitBackendExit(ctx, pool, backend, opts.lockTimeout()+opts.statementTimeout(), opts.sleep()); err != nil {
		// INV: LK-4
		return SwappedTable{}, refuse(CauseOutcomeAmbiguous, []error{lost, err},
			"the outcome of the cutover of %s.%s cannot be read while its attempt is still running", schema, source)
	}
	swapped, err := readOutcome(ctx, pool, ready.built.Proof(), opts.lockTimeout()+opts.statementTimeout())
	switch {
	case err == nil:
		// INV: LK-4
		swapped.attempts = attempt
		swapped.carried = carried
		swapped.oldPartitions = provenPartitions(ready.built.Proof())
		return swapped, nil
	case errors.Is(err, ErrNotSwapped):
		return SwappedTable{}, rolledBack(fmt.Errorf("cutover of %s.%s rolled back when its attempt was cut short: %w", schema, source, lost))
	case RefusalCauseOf(err) != "":
		// The catalog answered with a refusal of its own cause, such as a
		// relation the build never proved bearing the source's name.
		return SwappedTable{}, errors.Join(lost, err)
	default:
		// INV: LK-4
		return SwappedTable{}, refuse(CauseOutcomeAmbiguous, []error{lost, err},
			"the outcome of the cutover of %s.%s cannot be read from the catalog", schema, source)
	}
}

// readOutcome reads the swap's outcome from a fresh connection, in a
// read-only transaction that is rolled back either way. The read runs
// under the caller's stripped cancellation, so bound bounds it instead: a
// server that accepts the connection and then stalls ends the read rather
// than holding the caller.
func readOutcome(ctx context.Context, pool *pgxpool.Pool, expected Proof, bound time.Duration) (SwappedTable, error) {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return SwappedTable{}, fmt.Errorf("inspect cutover outcome for %s.%s: %w", expected.Schema, expected.SourceTable, err)
	}
	defer func() {
		// Redundant safety closer: a read-only transaction that is
		// rolled back below either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	swapped, err := readSwappedTable(ctx, tx, expected)
	if err != nil {
		return SwappedTable{}, err
	}
	if err := tx.Rollback(ctx); err != nil {
		return SwappedTable{}, fmt.Errorf("inspect cutover outcome for %s.%s: %w", expected.Schema, expected.SourceTable, err)
	}
	return swapped, nil
}

// outcomeUnknown reports whether a failed attempt ended without an answer
// from the server: its COMMIT failed without the server's rollback
// (commitFailure), the connection was lost, or the context ended while a
// statement was in flight. pgx answers an ended context by cancelling the
// statement, but the cancel request travels separately from the statement
// and may never arrive; either way the server finishes what it was doing
// on its own, so the outcome has to be read, not inferred.
func outcomeUnknown(err error) bool {
	if _, ok := errors.AsType[*commitUnansweredError](err); ok {
		return true
	}
	return connectionLost(err) || contextEnded(err)
}

// contextEnded reports whether the failure is the caller's context being
// cancelled or timing out.
func contextEnded(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// connectionLost reports whether a failed attempt lost its connection
// rather than receiving an answer: the server terminated the backend, a
// connection-exception SQLSTATE came back, the socket failed, or pgx
// reports the connection closed. Only then is the outcome unknown.
//
// pgx reports a connection that closed while it waited for the answer as
// ErrConnClosed and not as safe to retry, since the statement may have
// reached the server, so both are checked.
func connectionLost(err error) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return connectionEndedCode(pgErr.Code)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, pgconn.ErrConnClosed) || pgconn.SafeToRetry(err)
}

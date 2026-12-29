package schemachange

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
)

// ErrLockRetriesExhausted reports that every bounded attempt to take ACCESS
// EXCLUSIVE on the source timed out behind other lock holders (LK-2). The
// swap executed nothing; the error wraps the server's last lock_timeout
// refusal, so errors.As against *pgconn.PgError still reaches it.
var ErrLockRetriesExhausted = errors.New("cutover lock retries exhausted")

// LockRetriesExhaustedError is the error the swap returns, wrapped as
// ErrCutoverRolledBack, once every bounded attempt has ended without the
// lock. It matches ErrLockRetriesExhausted with errors.Is and unwraps to
// the last attempt's failure: the holder that outlasted the wait outside
// the lock queue, or the server's lock_timeout or deadlock refusal.
type LockRetriesExhaustedError struct {
	// Schema and Table name the source the swap could not lock.
	Schema, Table string
	// Attempts is how many attempts ran, every one of which ended
	// without the lock: the run's lock attempts.
	Attempts int
	// Last is the failure that ended the last attempt.
	Last error
}

// Error implements the error interface.
func (e *LockRetriesExhaustedError) Error() string {
	return fmt.Sprintf("%s after %d attempts on %s.%s: %v", ErrLockRetriesExhausted, e.Attempts, e.Schema, e.Table, e.Last)
}

// Unwrap exposes the sentinel and the last attempt's failure.
func (e *LockRetriesExhaustedError) Unwrap() []error {
	return []error{ErrLockRetriesExhausted, e.Last}
}

// ErrCutoverRolledBack reports a failed swap whose source is known to be
// live: every attempt rolled back, so the shadow is still in place and the
// caller may retry Cutover. It wraps the failure itself — a lock exhaustion,
// a refusal, a drain error, a statement error the server answered, or a
// lost connection, an ended context, or a COMMIT the server did not answer
// with a rollback whose attempt the catalog showed rolled back. A failure
// that does not carry it says nothing about the source: an option or proof
// refused before any connection opened, an inspection that itself failed,
// or an outcome the cutover could not read (cutover-outcome-ambiguous). An
// orchestrator decides
// whether to retry with errors.Is(err, ErrCutoverRolledBack).
var ErrCutoverRolledBack = errors.New("cutover rolled back")

// SQLSTATE codes a bounded ACCESS EXCLUSIVE acquisition retries on: the
// lock_timeout expiry every attempt is designed to end in, and a deadlock
// the server resolved by cancelling this side.
const (
	codeLockNotAvailable = "55P03"
	codeDeadlockDetected = "40P01"
)

// Default bounds for the ACCESS EXCLUSIVE acquisition: five tries with a
// half-second step keeps the whole retry window under the default
// statement_timeout while giving a busy table several chances.
const (
	defaultLockAttempts = 5
	defaultLockBackoff  = 500 * time.Millisecond
)

// MaxLockAttempts is the most attempts CutoverOptions.LockAttempts may
// ask for. Each attempt may wait its lock timeout outside the lock queue
// and its lock timeout again in it, and a live run waits outside the
// queue for all of them before its swap, so the cap keeps a reader-blocked
// cutover's stop within minutes at the longest lock timeout allowed.
const MaxLockAttempts = 10

// DrainFunc flushes every captured change through the final WAL position
// into the shadow, inside the swap transaction and after ACCESS EXCLUSIVE
// on the source has excluded every writer, so no row can change after the
// drain and before the rename. The transaction is bounded by the swap's
// options and runs as the table's owner. A nil DrainFunc drains nothing: a
// quiesced table, or a caller that has already applied the final position
// and verified the shadow with a quiesced pass since. A proof a live pass
// minted (checksum.VerifiedShadow.Live) is refused without a drain, since
// the stream still carries the changes the proof does not cover.
//
// The drain runs once per attempt. An attempt can still fail after the
// drain — a lock wait later in the transaction times out, say — and that
// rolls back everything the drain applied; the next attempt calls the
// drain again against a shadow holding none of the previous run's work.
// Derive what to apply from durable state (the captured changes and the
// position they end at), never from what an earlier call consumed.
type DrainFunc func(ctx context.Context, tx pgx.Tx) error

// CutoverOptions bounds the swap transaction and the ACCESS EXCLUSIVE
// acquisition that opens it. Zero values take the defaults; Options bounds
// every lock wait and statement inside the transaction as it does for the
// other shadow operations.
type CutoverOptions struct {
	Options
	// LockAttempts is how many times the swap tries to take ACCESS
	// EXCLUSIVE before giving up (LK-2), at most MaxLockAttempts. Zero
	// means the default, five. Options.LockTimeout bounds each attempt's
	// wait outside the lock queue and each lock wait in it, and must be
	// shorter than half of Options.StatementTimeout, since the swap waits
	// for the source's lock and the shadow's in one statement. Cutover and
	// the Runner refuse other options with ErrInvalidOptions before any
	// attempt, so a statement timeout at or under twice the lock timeout
	// (six seconds with the default three-second lock timeout) is refused.
	LockAttempts int
	// LockBackoff is the wait after the first failed attempt; each later
	// wait is one step longer. Zero means the default.
	LockBackoff time.Duration
	// Sleep waits between attempts, between polls of the catalog while a
	// lost attempt's backend is followed to its exit, and between reads of
	// pg_locks while the wait outside the lock queue watches a reader or
	// writer of either table; nil waits on the wall clock. Tests inject one
	// to drive the retry loop without real time passing. A Sleep that
	// returns at once makes that wait read pg_locks back to back until
	// Clock passes its limit, so an injected Sleep needs a Clock that
	// advances with it.
	Sleep func(ctx context.Context, d time.Duration) error
	// Clock times the wait outside the lock queue against its limit, and
	// the compare of the keys a live pass left for the swap, which
	// SwappedTable.CarriedCompare reports; nil reads the wall clock. Now is
	// also called inside the swap's ACCESS EXCLUSIVE lock, so it must
	// return at once: every moment it takes there is a moment the table is
	// held.
	Clock progress.Clock

	// requireWriteFence makes the swap of a quiesced proof refuse unless the
	// source still carries the engine's write fence. Only the Runner, which
	// installs the fence, sets it; a caller of Cutover that quiesces the
	// table by its own means has no fence to find.
	requireWriteFence bool
	// holderReport receives the holder a wait outside the lock queue is
	// waiting on, and nil when the wait ends; nil reports nothing. Only the
	// Runner, which has a tracker to report to, sets it.
	holderReport func(*progress.LockHolderWait)
}

// withWriteFence is the options with the swap held to the write fence.
func (o CutoverOptions) withWriteFence() CutoverOptions {
	o.requireWriteFence = true
	return o
}

// validate refuses bounds the retry loop could not honour.
func (o CutoverOptions) validate() error {
	if err := o.Options.validate(); err != nil {
		return err
	}
	// INV: LK-2
	if o.LockAttempts < 0 {
		return fmt.Errorf("%w: lock attempts %d is negative; use zero for the default", ErrInvalidOptions, o.LockAttempts)
	}
	if o.LockAttempts > MaxLockAttempts {
		return fmt.Errorf("%w: lock attempts %d is above the most allowed, %d", ErrInvalidOptions, o.LockAttempts, MaxLockAttempts)
	}
	if o.LockBackoff < 0 {
		return fmt.Errorf("%w: lock backoff %s is negative; use zero for the default", ErrInvalidOptions, o.LockBackoff)
	}
	// The swap locks the source and the shadow in one statement, and
	// lock_timeout bounds each of the two lock waits while
	// statement_timeout bounds the statement. Two waits that do not fit
	// inside it end on the statement timeout, which the retry loop does
	// not retry, so the run would stop with the rest of its attempts never
	// tried.
	if 2*o.lockTimeout() >= o.statementTimeout() {
		return fmt.Errorf("%w: lock timeout %s must be shorter than half the swap's statement timeout %s, since the swap waits for two locks in one statement",
			ErrInvalidOptions, o.lockTimeout(), o.statementTimeout())
	}
	return nil
}

func (o CutoverOptions) lockAttempts() int {
	if o.LockAttempts == 0 {
		return defaultLockAttempts
	}
	return o.LockAttempts
}

func (o CutoverOptions) lockBackoff() time.Duration {
	if o.LockBackoff == 0 {
		return defaultLockBackoff
	}
	return o.LockBackoff
}

func (o CutoverOptions) sleep() func(context.Context, time.Duration) error {
	if o.Sleep == nil {
		return sleepContext
	}
	return o.Sleep
}

func (o CutoverOptions) clock() progress.Clock {
	if o.Clock == nil {
		return progress.WallClock{}
	}
	return o.Clock
}

// sleepContext waits for d or until ctx ends, whichever comes first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Cutover swaps the verified shadow in for the source, in one transaction
// under ACCESS EXCLUSIVE on both tables, and returns the SwappedTable proof
// of what the live catalog now holds. Each attempt first waits outside the
// lock queue, for at most the lock timeout, while a reader or writer holds
// either table, and requests no lock while one does; once none is seen,
// the transaction takes the lock under lock_timeout. An attempt whose
// holder outlasted the wait, whose lock wait timed out, or whose deadlock
// the server broke, rolls back and tries again after a bounded backoff —
// the engine never queues behind readers (LK-2), and the error after the
// last attempt names the holder that outlasted it. Under the lock it runs the
// caller's drain, re-runs the ST-5 checklist so the pairing it renames by
// is as fresh as the lock, compares on both sides every key a live
// verification pass left for the swap and refuses the swap if any differs
// (cutover-carried-diverged), renames the source and its dependents to their
// derived _old names and the shadow and its paired dependents to the names
// the source held (D8), hands every sequence and identity to the live table
// (D5), re-reads the catalog to confirm each rename and handoff took, and
// commits. The old table is left in place for DropOldTable (D9).
//
// A failed attempt is never assumed to have rolled back: an attempt that
// lost its connection, whose context ended, or whose COMMIT the server did
// not answer with a rollback is followed to its backend's exit on the
// server, and only then is the catalog read from a fresh
// connection to learn which relation now bears the source name (LK-4). A
// commit the client never heard of is reported as the success it was; a
// name neither the source nor the shadow bears is refused rather than
// guessed at. Every failure that leaves the source live wraps
// ErrCutoverRolledBack, so a caller can tell "retry later" from "do not
// assume" without reading the message.
//
// The caller holds the per-table lock (LK-1) and passes the CutoverReady
// the gate minted; a zero proof is refused before any connection opens.
//
// A partition tree's CutoverReady, which GateCutoverTree mints, is refused
// as preflight.ErrCopySwapProofMismatch before anything runs: the tree's
// swap is not this one.
func Cutover(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, ready CutoverReady, drain DrainFunc, opts CutoverOptions) (SwappedTable, error) {
	if err := opts.validate(); err != nil {
		return SwappedTable{}, err
	}
	if ready.built.target.Tree() {
		return SwappedTable{}, fmt.Errorf("%w: %s.%s is the root of a partition tree, whose swap Cutover does not make", preflight.ErrCopySwapProofMismatch, ready.built.Schema(), ready.built.SourceTable())
	}
	if err := checkCutoverProofs(ready.built, ready.verified); err != nil {
		return SwappedTable{}, err
	}
	if err := checkDrain(ready.verified, drain); err != nil {
		return SwappedTable{}, err
	}
	if err := requireTableLock(lock, ready.built.Schema(), ready.built.SourceTable()); err != nil {
		return SwappedTable{}, err
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	swapped, err := cutoverWithRetry(ctx, pool, lock, ready, drain, opts)
	if err != nil {
		return SwappedTable{}, lockLossCause(lock, err)
	}
	return swapped, nil
}

// checkDrain refuses a live proof with no drain to finish it: a pass that
// ran while the stream wrote the shadow proved the shadow equal to the
// source only as of the position it settled against, and the changes since
// are applied by the drain under the swap's ACCESS EXCLUSIVE lock, after
// which no row can change before the rename. A quiesced proof needs no
// drain, and a drain with a quiesced proof applies nothing.
func checkDrain(verified checksum.VerifiedShadow, drain DrainFunc) error {
	// INV: CO-1
	if verified.Live() && drain == nil {
		return refuse(CauseCutoverUndrained, nil, "verified shadow proof for %s.%s was minted by a live pass, and no drain was supplied to apply the stream's changes since under the swap lock",
			verified.Schema(), verified.Table())
	}
	return nil
}

// cutoverWithRetry is the LK-2 loop around one swap attempt. A holder that
// outlasted the attempt's wait outside the lock queue means no lock was
// requested and nothing ran, and a lock timeout or a deadlock is the server
// telling this side it rolled back, so on each the loop waits out the
// backoff and tries again. A lost connection, an ended context, or a
// COMMIT the server did not answer with a rollback says nothing about the
// outcome, so the attempt is followed to its end and the catalog asked
// (LK-4) before
// anything is returned. Every other failure is a refusal or a statement
// error the server answered, which means the transaction rolled back, and
// the loop returns it marked as such.
func cutoverWithRetry(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, ready CutoverReady, drain DrainFunc, opts CutoverOptions) (SwappedTable, error) {
	attempts := opts.lockAttempts()
	var last error
	for attempt := 1; attempt <= attempts; attempt++ {
		swapped, backend, err := awaitAndSwap(ctx, pool, lock, ready, drain, opts)
		if err == nil {
			swapped.attempts = attempt
			return swapped, nil
		}
		if outcomeUnknown(err) {
			return resolveUnknownOutcome(ctx, pool, ready, backend, attempt, swapped.carried, err, opts)
		}
		if !lockRetryable(err) {
			return SwappedTable{}, rolledBack(err)
		}
		last = err
		if attempt == attempts {
			break
		}
		if err := opts.sleep()(ctx, opts.lockBackoff()*time.Duration(attempt)); err != nil {
			return SwappedTable{}, rolledBack(err)
		}
	}
	// INV: LK-2
	return SwappedTable{}, rolledBack(&LockRetriesExhaustedError{
		Schema: ready.built.Schema(), Table: ready.built.SourceTable(), Attempts: attempts, Last: last,
	})
}

// awaitAndSwap is one attempt: the wait outside the lock queue, bounded by
// the lock timeout the attempt would otherwise spend in the queue, then,
// when no reader or writer was left holding either table, the swap
// transaction. A holder that outlasts the wait ends the attempt with no
// transaction begun.
func awaitAndSwap(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, ready CutoverReady, drain DrainFunc, opts CutoverOptions) (SwappedTable, swapBackend, error) {
	if err := awaitSwapLocks(ctx, pool, ready.built, opts.lockTimeout(), opts); err != nil {
		return SwappedTable{}, swapBackend{}, err
	}
	return swapOnce(ctx, pool, lock, ready, drain, opts)
}

// lockRetryable reports whether a failed attempt ended the way a bounded
// lock acquisition is designed to end: a reader or writer outlasted the
// wait outside the lock queue, so no lock was requested; the lock wait
// timed out; or the server broke a deadlock by cancelling this side. The
// last two are answers from the server, so the transaction is known to
// have rolled back; the first began none.
func lockRetryable(err error) bool {
	if lingeringHolder(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == codeLockNotAvailable || pgErr.Code == codeDeadlockDetected
}

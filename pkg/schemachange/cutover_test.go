package schemachange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

// Zero bounds take the defaults and a negative bound is refused: a negative
// attempt count would run the loop zero times and report exhaustion without
// ever trying, and a negative backoff would fire the timer at once.
func TestCutoverOptionsValidateRefusesNegativeBounds(t *testing.T) {
	require.NoError(t, CutoverOptions{}.validate())
	assert.Equal(t, defaultLockAttempts, CutoverOptions{}.lockAttempts())
	assert.Equal(t, defaultLockBackoff, CutoverOptions{}.lockBackoff())
	assert.Equal(t, 2, CutoverOptions{LockAttempts: 2}.lockAttempts())
	assert.Equal(t, time.Second, CutoverOptions{LockBackoff: time.Second}.lockBackoff())

	require.ErrorIs(t, CutoverOptions{LockAttempts: -1}.validate(), ErrInvalidOptions)
	require.ErrorIs(t, CutoverOptions{LockBackoff: -time.Millisecond}.validate(), ErrInvalidOptions)
	require.ErrorIs(t, CutoverOptions{Options: Options{LockTimeout: time.Microsecond}}.validate(), ErrInvalidOptions,
		"the embedded transaction bounds are validated too")
}

// The attempts are capped, so no caller can turn the bounded retry into a
// wait of hours, and two lock timeouts must fit inside the swap's
// statement timeout: the swap waits for the source's lock and the
// shadow's in one statement, and a statement timeout that ends those waits
// is not retried. The defaults pass both checks.
func TestCutoverOptionsValidateRefusesUnboundedBudgets(t *testing.T) {
	require.NoError(t, CutoverOptions{LockAttempts: MaxLockAttempts}.validate())
	require.ErrorIs(t, CutoverOptions{LockAttempts: MaxLockAttempts + 1}.validate(), ErrInvalidOptions)

	require.NoError(t, CutoverOptions{Options: Options{LockTimeout: 14 * time.Second}}.validate(),
		"two 14s waits fit inside the default 30s statement timeout")
	require.ErrorIs(t, CutoverOptions{Options: Options{LockTimeout: 20 * time.Second}}.validate(), ErrInvalidOptions,
		"two 20s waits do not fit inside the default 30s statement timeout")
	require.ErrorIs(t, CutoverOptions{Options: Options{LockTimeout: 15 * time.Second}}.validate(), ErrInvalidOptions,
		"two 15s waits fill the default statement timeout exactly")
	require.ErrorIs(t, CutoverOptions{Options: Options{LockTimeout: 2 * time.Second, StatementTimeout: 3 * time.Second}}.validate(), ErrInvalidOptions,
		"two 2s waits do not fit inside a caller's own 3s statement timeout")
	require.ErrorIs(t, CutoverOptions{Options: Options{StatementTimeout: 6 * time.Second}}.validate(), ErrInvalidOptions,
		"two of the default 3s lock waits fill a 6s statement timeout")
}

// The exhausted retry names its attempts in a typed field and still
// matches the sentinel and reaches the last attempt's failure.
func TestLockRetriesExhaustedErrorUnwrapsToTheSentinelAndTheLastFailure(t *testing.T) {
	last := &pgconn.PgError{Code: codeLockNotAvailable}
	err := rolledBack(&LockRetriesExhaustedError{Schema: "app", Table: "orders", Attempts: 2, Last: last})

	exhausted, ok := errors.AsType[*LockRetriesExhaustedError](err)
	require.True(t, ok)
	assert.Equal(t, 2, exhausted.Attempts)
	require.ErrorIs(t, err, ErrLockRetriesExhausted)
	require.ErrorIs(t, err, ErrCutoverRolledBack)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok)
	assert.Equal(t, codeLockNotAvailable, pgErr.Code)
}

// The wait outside the lock queue before a live run's swap lasts as long
// as the bounded attempts would: every attempt's lock_timeout plus the
// backoff between them, which grows by one step after each failure. At the
// defaults that is 5 × 3 s of lock waits and 0.5 s × (1+2+3+4) of backoff.
func TestHolderWaitWindowIsTheCutoversWholeRetryWindow(t *testing.T) {
	assert.Equal(t, 20*time.Second, CutoverOptions{}.holderWaitWindow())
	assert.Equal(t, 2*time.Second+100*time.Millisecond, CutoverOptions{
		Options:      Options{LockTimeout: time.Second},
		LockAttempts: 2,
		LockBackoff:  100 * time.Millisecond,
	}.holderWaitWindow(), "2 × 1 s of lock waits and one 100 ms backoff step")
}

// Only the ends a bounded lock acquisition is designed for are retried: a
// reader or writer that outlasted the wait outside the lock queue, so no
// lock was requested, lock_timeout expiry, and a deadlock the server broke.
// A statement timeout, a refusal, or a plain error ends the loop, because
// retrying them would not change the answer.
func TestLockRetryableMatchesOnlyTheBoundedLockEnds(t *testing.T) {
	assert.True(t, lockRetryable(fmt.Errorf("cutover: %w", &executor.LingeringHolderError{PID: 4242, Table: "s.t", Watched: time.Second})))
	assert.True(t, lockRetryable(fmt.Errorf("lock: %w", &pgconn.PgError{Code: codeLockNotAvailable})))
	assert.True(t, lockRetryable(&pgconn.PgError{Code: codeDeadlockDetected}))

	assert.False(t, lockRetryable(&pgconn.PgError{Code: "57014"}), "a statement timeout is not a lock wait")
	assert.False(t, lockRetryable(refuse(CauseSwapMismatch, nil, "catalog differs")))
	assert.False(t, lockRetryable(errors.New("not a server answer")))
	assert.False(t, lockRetryable(nil))
}

// A lost connection is recognised by the server's own termination codes,
// any connection-exception class code, a network error, an EOF, pgx's
// report that the connection closed while it waited for the answer, or its
// report that nothing was sent; the answers the server did give — a lock
// timeout, a statement timeout — are not lost connections, so the outcome
// of those attempts is never inspected as if it were unknown.
func TestConnectionLostDistinguishesLostConnectionsFromServerAnswers(t *testing.T) {
	assert.True(t, connectionLost(&pgconn.PgError{Code: codeAdminShutdown}), "pg_terminate_backend")
	assert.True(t, connectionLost(&pgconn.PgError{Code: codeCrashShutdown}))
	assert.True(t, connectionLost(fmt.Errorf("commit: %w", &pgconn.PgError{Code: "08006"})), "connection_failure")
	assert.True(t, connectionLost(&net.OpError{Op: "write", Err: errors.New("broken pipe")}))
	assert.True(t, connectionLost(fmt.Errorf("read: %w", io.EOF)))
	assert.True(t, connectionLost(io.ErrUnexpectedEOF))
	assert.True(t, connectionLost(fmt.Errorf("commit: %w", pgconn.ErrConnClosed)),
		"pgx reports a connection that closed while waiting for the answer as ErrConnClosed, not as safe to retry")

	assert.False(t, connectionLost(&pgconn.PgError{Code: codeLockNotAvailable}))
	assert.False(t, connectionLost(&pgconn.PgError{Code: "57014"}), "a statement timeout is an answer")
	assert.False(t, connectionLost(context.Canceled), "a cancelled context is the caller's decision, not a lost link")
	assert.False(t, connectionLost(nil))
}

// A caller's context ending mid-attempt leaves the outcome unknown just as
// a lost connection does: the COMMIT may have reached the server before
// the client stopped waiting for its answer. The server's own answers do
// not, so a lock or statement timeout is never inspected as unknown.
func TestOutcomeUnknownCoversLostConnectionsAndEndedContexts(t *testing.T) {
	assert.True(t, outcomeUnknown(fmt.Errorf("commit: %w", context.Canceled)))
	assert.True(t, outcomeUnknown(context.DeadlineExceeded))
	assert.True(t, outcomeUnknown(&pgconn.PgError{Code: codeAdminShutdown}), "a lost connection stays unknown")

	assert.False(t, outcomeUnknown(&pgconn.PgError{Code: codeLockNotAvailable}), "a lock timeout is the server's answer")
	assert.False(t, outcomeUnknown(&pgconn.PgError{Code: "57014"}), "a statement timeout is the server's answer")
	assert.False(t, outcomeUnknown(errors.New("plain failure")))
	assert.False(t, outcomeUnknown(nil))
}

// A failed COMMIT of the swap is a known rollback only when the server
// answered it: the ROLLBACK pgx reports for an aborted transaction, or a
// server error of severity ERROR such as a deferred unique check. Any other
// failure leaves the outcome unknown, including an error shape no list
// here knows, so a driver, pooler, or proxy that reports a lost commit its
// own way still sends the cutover to read the catalog rather than call the
// swap rolled back.
func TestCommitFailureIsUnknownUnlessTheServerAnswered(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("commit cutover of app.orders: %w", err) }
	serverError := func(severity, code string) error {
		return wrap(&pgconn.PgError{SeverityUnlocalized: severity, Code: code})
	}

	assert.False(t, outcomeUnknown(commitFailure(wrap(pgx.ErrTxCommitRollback))), "the server sent ROLLBACK")
	assert.False(t, outcomeUnknown(commitFailure(serverError("ERROR", "23505"))), "a deferred unique check failed at COMMIT")
	assert.False(t, outcomeUnknown(commitFailure(serverError("ERROR", "40001"))), "a serialization failure at COMMIT is the server's rollback")

	assert.True(t, outcomeUnknown(commitFailure(wrap(errors.New("proxy: upstream reset")))), "an unrecognised failure is not a rollback")
	assert.True(t, outcomeUnknown(commitFailure(serverError("ERROR", "08006"))), "a connection exception is no answer")
	assert.True(t, outcomeUnknown(commitFailure(serverError("FATAL", codeAdminShutdown))), "a terminated backend is no answer")
	assert.True(t, outcomeUnknown(commitFailure(serverError("ERROR", "40003"))), "statement_completion_unknown is no answer, even at severity ERROR")
	assert.True(t, outcomeUnknown(commitFailure(serverError("FATAL", "25P03"))), "a session that ended is no answer, whatever its code")
	assert.True(t, outcomeUnknown(commitFailure(wrap(&pgconn.PgError{Code: "23505"}))), "a server error without a severity is not known to be the server's answer")

	assert.False(t, outcomeUnknown(errors.New("proxy: upstream reset")), "outside COMMIT, a statement the server failed rolled back")
}

// The catalog read that settles an unknown outcome runs under a context the
// caller's cancellation no longer governs, so its own bound is what ends it
// when a server accepts the connection and then never answers.
func TestReadOutcomeEndsWhenTheServerStopsAnswering(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu       sync.Mutex
		accepted []net.Conn
		wg       sync.WaitGroup
	)
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c)
			mu.Unlock()
		}
	})
	t.Cleanup(func() {
		assert.NoError(t, ln.Close())
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range accepted {
			assert.NoError(t, c.Close())
		}
	})
	pc, err := pgxpool.ParseConfig("postgres://stalled@" + ln.Addr().String() + "/stalled?sslmode=disable")
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	done := make(chan error, 1)
	go func() {
		_, err := readOutcome(context.WithoutCancel(t.Context()), pool, Proof{Schema: "app", SourceTable: "orders"}, 200*time.Millisecond)
		done <- err
	}()
	const readDeadline = 10 * time.Second
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(readDeadline):
		t.Fatal("the outcome read did not end while the server stayed silent")
	}
}

// The identity clause replays every declared option of the source
// sequence and nothing about its position, so the recreated sequence's
// catalog row equals the source's and the position is set separately.
func TestIdentityClauseReplaysTheDeclaredOptions(t *testing.T) {
	always := IdentityColumn{Column: "id", Always: true, Options: SequenceOptions{
		Start: 10, Increment: 2, Min: 1, Max: 9223372036854775807, Cache: 1, Cycle: false,
	}}
	assert.Equal(t,
		"GENERATED ALWAYS AS IDENTITY (INCREMENT BY 2 MINVALUE 1 MAXVALUE 9223372036854775807 START WITH 10 CACHE 1 NO CYCLE)",
		identityClause(always))

	byDefault := IdentityColumn{Column: "seqno", Always: false, Options: SequenceOptions{
		Start: -1, Increment: -1, Min: -100, Max: -1, Cache: 20, Cycle: true,
	}}
	assert.Equal(t,
		"GENERATED BY DEFAULT AS IDENTITY (INCREMENT BY -1 MINVALUE -100 MAXVALUE -1 START WITH -1 CACHE 20 CYCLE)",
		identityClause(byDefault))
}

// The default sleep ends early with the context's error, so a cancelled
// cutover does not sit out a backoff before noticing; a zero wait returns
// at once.
func TestSleepContextReturnsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
	require.NoError(t, sleepContext(t.Context(), 0))
}

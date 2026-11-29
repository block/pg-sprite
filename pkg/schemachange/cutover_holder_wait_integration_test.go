package schemachange_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// holderApplication is the application_name the tests' lock holders set,
// so a test can check the swap names the client that held it up.
const holderApplication = "nightly-report"

// holdReader opens a transaction on a connection of its own that reads the
// table under holderApplication and stays open, idle in transaction, so it
// holds ACCESS SHARE until released, as a report left open would. It
// returns the reader's backend and the func that releases it.
func holdReader(t *testing.T, url, qualified string) (pid uint32, release func()) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SET LOCAL application_name = '`+holderApplication+`'`)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM `+qualified+` LIMIT 1`).Scan(&pid))
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		ctx := context.WithoutCancel(t.Context())
		assert.NoError(t, tx.Rollback(ctx))
		assert.NoError(t, conn.Close(ctx))
	}
	t.Cleanup(release)
	return pid, release
}

// holdShareUpdateExclusive opens a transaction that holds SHARE UPDATE
// EXCLUSIVE on the table, as VACUUM, ANALYZE, or CREATE INDEX CONCURRENTLY
// does, until released. The swap does not wait outside the lock queue for
// such a holder, since waiting cannot outlast maintenance; its attempts
// request the lock and the lock budget bounds them.
func (f shadowFixture) holdShareUpdateExclusive(t *testing.T, table string) func() {
	t.Helper()
	holder, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = holder.Exec(t.Context(), `LOCK TABLE `+pgx.Identifier{f.schema, table}.Sanitize()+` IN SHARE UPDATE EXCLUSIVE MODE`)
	require.NoError(t, err)
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		assert.NoError(t, holder.Rollback(context.WithoutCancel(t.Context())))
	}
	t.Cleanup(release)
	return release
}

// A reader holding the source when the swap begins is waited out before
// the swap requests its lock: the reader is released from inside the
// wait's first sleep, the read after it finds the table free, and the
// first attempt takes the lock at once. Had the attempt requested the lock
// while the reader held the table, it would have timed out behind the
// reader and needed a second attempt, with every writer of the table
// queued behind it meanwhile (LK-2).
func TestCutoverWaitsOutsideTheLockQueueUntilAReaderLetsGo(t *testing.T) {
	f := newShadowFixture(t)
	f.createOrders(t)
	s := f.stage(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`)
	_, release := holdReader(t, f.cfg.URL, pgx.Identifier{f.schema, "orders"}.Sanitize())

	var slept []time.Duration
	opts := schemachange.CutoverOptions{
		Options:      schemachange.Options{LockTimeout: time.Second},
		LockAttempts: 3,
		LockBackoff:  5 * time.Second,
		Sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			release()
			return nil
		},
	}
	swapped, err := f.cutover(t, s, opts)
	require.NoError(t, err)

	assert.Equal(t, 1, swapped.Attempts(), "the one attempt requested its lock only once the reader had gone")
	assert.Equal(t, []time.Duration{200 * time.Millisecond}, slept,
		"one gap between two reads of the lock holders, and no backoff")
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"))
}

// A reader that holds the source through every attempt's wait stops the
// swap without the swap ever requesting its lock, so no writer queues
// behind it: the error after the bounded attempts names the reader's
// backend, its state, and its client, carries no lock_timeout answer from
// the server, and leaves the source live and the shadow in place for a
// later retry (LK-2).
func TestCutoverStopsWithoutRequestingItsLockWhenAReaderOutlastsEveryAttempt(t *testing.T) {
	f := newShadowFixture(t)
	f.createOrders(t)
	s := f.stage(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`)
	readerPID, _ := holdReader(t, f.cfg.URL, pgx.Identifier{f.schema, "orders"}.Sanitize())

	opts := schemachange.CutoverOptions{
		Options:      schemachange.Options{LockTimeout: 300 * time.Millisecond},
		LockAttempts: 2,
		LockBackoff:  50 * time.Millisecond,
	}
	_, err := f.cutover(t, s, opts)

	require.ErrorIs(t, err, schemachange.ErrLockRetriesExhausted)
	require.ErrorIs(t, err, schemachange.ErrCutoverRolledBack, "nothing ran, so the caller may retry")
	var holder *executor.LingeringHolderError
	require.ErrorAs(t, err, &holder, "the last attempt's holder is named")
	assert.Equal(t, readerPID, holder.PID)
	assert.Equal(t, f.schema+".orders", holder.Table)
	assert.Equal(t, "idle in transaction", holder.State)
	assert.Equal(t, holderApplication, holder.ApplicationName)
	assert.Positive(t, holder.QueryAge, "the reader's last query started before the wait")
	assert.False(t, errors.As(err, new(*pgconn.PgError)), "no attempt requested the lock, so the server never answered one")
	assert.Equal(t, executor.CodeBudgetLockExceeded, executor.OutcomeCode(err))
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "orders"), "the source is still live")
	assert.True(t, f.relationExists(t, s.built.ShadowTable()), "the shadow is kept for a later attempt")
}

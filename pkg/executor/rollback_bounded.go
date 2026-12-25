package executor

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// rollbackBounded rolls tx back on a context detached from ctx's
// cancellation, so a stopped caller's rollback still reaches the server, and
// capped at sessionCleanupTimeout, so a rollback whose round trip stalls on a
// live session cannot hold the caller past its stop. A rollback that fails,
// the cap running out included, makes pgx close the connection, and the
// pool destroys a closed connection on release rather than reuse it in an
// unknown transaction state. The cap bounds the client's wait only; the
// server keeps the transaction's locks until it learns the session ended,
// so a transaction that must not outlive its client also sets
// idle_in_transaction_session_timeout.
//
// INV: LK-2 — it is the one bound on an executor transaction's rollback
// after a stop; every rollback of a transaction the executor opens, the
// deferred closer's and a preview's, goes through it.
func rollbackBounded(ctx context.Context, tx pgx.Tx) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	return tx.Rollback(rollbackCtx)
}

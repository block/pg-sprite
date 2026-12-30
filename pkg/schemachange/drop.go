package schemachange

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// DropShadow removes the shadow an earlier build left behind, in one bounded
// transaction under SET LOCAL ROLE owner and only while the caller holds the
// table lock, so a drop can never race a build or a copy on the same table.
// It drops only a plain table owned by the source's owner under the shadow's
// name — anything else wearing that name is not this engine's shadow and is
// refused (ST-5) — and it drops without CASCADE: the shadow's identity
// defaults depend on the source's sequences, never the other way round, so
// the shadow owns nothing the source needs and a cascade could only reach
// objects the engine did not create. A missing shadow is ErrShadowNotFound.
// For a partition tree's proof the shadow is the shadow root, a partitioned
// table, which takes its shadow partitions with it; it is dropped only
// when every relation under it wears a shadow's name and the source's
// owner (requireDroppableShadowTree), so the drop cannot reach a table
// attached to the shadow root that this engine did not create.
func DropShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, opts Options) error {
	return dropShadowOf(ctx, pool, lock, target, opts)
}

// dropShadowOf is DropShadow for either proof of the table: a discard
// holds the shape proof alone.
func dropShadowOf(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable, opts Options) error {
	if err := opts.validate(); err != nil {
		return err
	}
	if err := checkProof(target); err != nil {
		return err
	}
	if err := requireTableLock(lock, target.Schema(), target.Table()); err != nil {
		return err
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	if err := dropShadow(ctx, pool, lock, target, opts); err != nil {
		return lockLossCause(lock, err)
	}
	return nil
}

func dropShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target provenTable, opts Options) error {
	shadow := ShadowName(target.Schema(), target.Table())
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin shadow drop: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	if err := setBuildSession(ctx, tx, target, opts); err != nil {
		return err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return err
	}
	// The proof's owner, not the live source's: the shadow was created under
	// SET LOCAL ROLE of the proof's owner, so that is the owner this
	// engine's shadow has, and the source may no longer exist to ask.
	if err := resolveDroppableShadow(ctx, tx, target); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DROP TABLE "+pgx.Identifier{target.Schema(), shadow}.Sanitize()); err != nil {
		return fmt.Errorf("drop shadow %s.%s: %w", target.Schema(), shadow, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit shadow drop: %w", err)
	}
	return nil
}

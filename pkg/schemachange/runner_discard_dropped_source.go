package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
)

// A live run's table dropped and made again under its name leaves the run's
// publication publishing no table, since DROP TABLE takes the table out of
// every publication. The slot's plain drop refuses such a publication, as it
// cannot tell it from one an operator emptied by hand. The run's checkpoint
// row can: its shadow proof records the source relation's OID, and when no
// relation bears that OID any more, the source was dropped, which is what
// emptied the publication. A discard or restart of the row then takes the
// publication with the slot, as a discard of a table since dropped does.

// slotDrop is how a discard or restart of a live row drops the row's slot
// and the publication of its name.
type slotDrop int

const (
	// slotDropRoutes takes only a publication of the route's shape
	// (decode.DropSlot).
	slotDropRoutes slotDrop = iota
	// slotDropOfDroppedSource also takes the route's publication that
	// publishes no table, once the run's recorded source is proven dropped
	// (decode.DropSlotOfDroppedSource).
	slotDropOfDroppedSource
)

// judgeLivePublication refuses, as resume-publication-foreign, a live row
// whose slot's drop would refuse the publication of the slot's name, and
// returns how the slot is to be dropped otherwise. A publication the plain
// drop refuses is taken when the row's recorded source relation no longer
// exists and the publication is the route's but for publishing no table.
func (r *Runner) judgeLivePublication(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, cp checkpoint.Checkpoint) (slotDrop, error) {
	refusal := requireDroppablePublication(ctx, pool, cp.Schema, cp.Table, cp.SlotName, decode.CheckPublicationDroppable)
	if _, foreign := errors.AsType[*decode.ForeignStateError](refusal); !foreign {
		return slotDropRoutes, refusal
	}
	dropped, err := r.recordedSourceDropped(ctx, pool, lock, cp)
	if err != nil {
		return slotDropRoutes, err
	}
	if !dropped {
		return slotDropRoutes, refusal
	}
	// INV: ST-3 — a publication that publishes no table is taken as the
	// route's only because the run's own source, by the OID its row
	// records, is proven dropped, which is what empties the route's
	// publication.
	if err := requireDroppablePublication(ctx, pool, cp.Schema, cp.Table, cp.SlotName, decode.CheckPublicationDroppableOfDroppedSource); err != nil {
		return slotDropRoutes, err
	}
	return slotDropOfDroppedSource, nil
}

// recordedSourceDropped reports whether no relation bears the source OID the
// row's shadow proof records, read under the table's lock. A proof that
// records no source OID proves nothing, and reads as not dropped.
func (r *Runner) recordedSourceDropped(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, cp checkpoint.Checkpoint) (bool, error) {
	proof, err := rowProof(cp)
	if err != nil {
		return false, err
	}
	if proof.SourceOID == 0 {
		return false, nil
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, fmt.Errorf("begin the source read for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if err := setBudgets(ctx, tx, r.opts.Shadow); err != nil {
		return false, err
	}
	if err := pinCatalogSearchPath(ctx, tx); err != nil {
		return false, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return false, lockLossCause(lock, err)
	}
	_, _, exists, err := lookupRelationName(ctx, tx, proof.SourceOID)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit the source read for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	return !exists, nil
}

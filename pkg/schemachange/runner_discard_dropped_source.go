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
	"github.com/block/pg-sprite/pkg/preflight"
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
// and the publication of its name: with decode.DropSlot, which takes only a
// publication of the route's shape, when droppedSource is nil, and with
// decode.DropSlotOfDroppedSource, which also takes the route's publication
// that publishes no table, under the proof droppedSource holds otherwise.
type slotDrop struct {
	droppedSource *preflight.DroppedSource
}

// judgeLivePublication refuses, as resume-publication-foreign, a live row
// whose slot's drop would refuse the publication of the slot's name, and
// returns how the slot is to be dropped otherwise. A publication the plain
// drop refuses is taken when the row's recorded source relation no longer
// exists and the publication is the route's but for publishing no table.
func (r *Runner) judgeLivePublication(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, cp checkpoint.Checkpoint) (slotDrop, error) {
	refusal := requireDroppablePublication(cp.Schema, cp.Table, cp.SlotName, decode.CheckPublicationDroppable(ctx, pool, cp.SlotName))
	if _, foreign := errors.AsType[*decode.ForeignStateError](refusal); !foreign {
		return slotDrop{}, refusal
	}
	source, dropped, err := r.recordedSourceDropped(ctx, pool, lock, cp)
	if err != nil {
		return slotDrop{}, err
	}
	if !dropped {
		return slotDrop{}, refusal
	}
	if source.DecodingName() != cp.SlotName {
		// INV: ST-3 — the drop takes the slot the proof names, which must
		// be the one the row records.
		return slotDrop{}, fmt.Errorf("%w (ST-3): the dropped-source proof of %s.%s names slot %s, the row records %s", ErrInvariantViolation, cp.Schema, cp.Table, source.DecodingName(), cp.SlotName)
	}
	// INV: ST-3 — a publication that publishes no table is taken as the
	// route's only because the run's own source, by the OID its row
	// records, is proven dropped, which is what empties the route's
	// publication.
	if err := requireDroppablePublication(cp.Schema, cp.Table, cp.SlotName, decode.CheckPublicationDroppableOfDroppedSource(ctx, pool, source)); err != nil {
		return slotDrop{}, err
	}
	return slotDrop{droppedSource: &source}, nil
}

// recordedSourceDropped proves, under the table's lock, that no relation
// bears the source OID the row's shadow proof records, and reports false
// when one does. A proof that records no source OID proves nothing, and
// reads as not dropped.
func (r *Runner) recordedSourceDropped(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, cp checkpoint.Checkpoint) (preflight.DroppedSource, bool, error) {
	proof, err := rowProof(cp)
	if err != nil {
		return preflight.DroppedSource{}, false, err
	}
	if proof.SourceOID == 0 {
		return preflight.DroppedSource{}, false, nil
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return preflight.DroppedSource{}, false, fmt.Errorf("begin the source read for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on any other path it ends the
		// read-only transaction, which the server also aborts with its
		// session.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if err := setBudgets(ctx, tx, r.opts.Shadow); err != nil {
		return preflight.DroppedSource{}, false, err
	}
	if err := pinCatalogSearchPath(ctx, tx); err != nil {
		return preflight.DroppedSource{}, false, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return preflight.DroppedSource{}, false, lockLossCause(lock, err)
	}
	source, err := preflight.CheckSourceDropped(ctx, tx, cp.Schema, cp.Table, proof.SourceOID)
	if errors.Is(err, preflight.ErrSourceStands) {
		return preflight.DroppedSource{}, false, nil
	}
	if err != nil {
		return preflight.DroppedSource{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return preflight.DroppedSource{}, false, fmt.Errorf("commit the source read for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	return source, true, nil
}

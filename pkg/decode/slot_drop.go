package decode

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// ErrSlotActive reports a slot DropIdleSlot found held by a walsender or a
// backend at the moment of the drop: whoever holds it is the judge of it,
// so the slot and its publication are left as found.
var ErrSlotActive = errors.New("replication slot is held by another process")

// ErrSlotDroppedPublicationLeft reports a drop that got as far as the slot
// and no further: no slot of the name remains — the drop removed it, or it
// was already absent — but the publication of the name was not dropped, so
// a caller that reports what it removed counts the slot as gone. It is
// joined with the publication drop's own error, a *ForeignStateError for a
// publication that is not the route's, so a caller routing on that error
// still sees it. The publication left wears the slot's name. A slot drop
// the server accepted whose replication connection then fails to close
// still goes on to the publication once the catalog shows no slot of the
// name, so a publication left after it is this error too, joined with the
// close's error as well.
var ErrSlotDroppedPublicationLeft = errors.New("no slot of the name remains; publication of its name left in place")

// ErrSlotDroppedConnectionNotClosed reports a drop that completed — the
// server accepted DROP_REPLICATION_SLOT, the catalog read on the pool no
// longer shows a slot of the name, and the publication of the name is
// dropped or was absent — whose replication connection then failed to
// close. It wraps the close's own error. Nothing of the slot or the
// publication remains, so a caller that reports what it removed counts
// both as gone and records the close's error; it is not a failure of the
// drop. A drop that failed, or that left the publication, returns its own
// error joined with the close's, without this sentinel, so errors.Is(err,
// ErrSlotDroppedConnectionNotClosed) never makes a partial drop read as
// complete. Store.ReapOrphanSlots counts such a slot dropped and goes on;
// the copy-and-swap runner and discard stop on the error as on any other,
// and a rerun finds no slot or publication left to drop. ReplaceSlot,
// which keeps the publication, returns its own error instead.
var ErrSlotDroppedConnectionNotClosed = errors.New("slot and publication dropped; closing the replication connection failed")

// DropSlot drops the engine's replication slot and publication of the given
// name from pool's database. The slot is dropped with DROP_REPLICATION_SLOT
// … WAIT on a fresh replication connection built from cfg, proven to be on
// the pool's own cluster and database before the drop is issued, so a
// walsender still holding the slot is waited for rather than failed on; ctx
// is the only bound on that wait, and a wait that ctx ends is cancelled on
// the server and reported as an error carrying ctx's own — never as a drop,
// and the slot stays for the holder to release and the next attempt to
// drop. The cancel request travels on a connection of its own, so a caller
// that must know what the server did re-reads InspectSlot. A drop is
// reported only once the catalog no longer shows the slot. A slot already absent is success, so the drop is
// idempotent.
//
// That catalog read runs on pool, not on the replication connection, so a
// replication connection that fails to close after the server accepted the
// drop does not stop it: once the read shows no slot of the name, the
// publication is dropped as after a clean drop, and the close's error comes
// back as ErrSlotDroppedConnectionNotClosed. A confirming read that fails is
// made once more on pool, and the drop is reported failed only when that
// one fails too; a slot of the name the read still shows is never reported
// dropped, and its publication stays.
//
// Only the engine's own state is dropped: a slot of the name that belongs to
// another database or is physical, and a publication of the name that is not
// one CreateSlot would have created, are refused with a *ForeignStateError
// and left as found — a foreign slot leaves the publication of the name in
// place too, since the whole name is then in dispute. The slot is dropped
// before the publication is judged, so a publication refused, or a
// publication drop that fails, after the slot is gone comes back as
// ErrSlotDroppedPublicationLeft joined with the publication's error: the
// slot is dropped and the publication stays. A name outside the
// engine's shape is an invariant violation. The reads that judge the slot,
// the server, and the publication do not consult pool's search_path, so a
// caller need not pin it. The slot is judged by the read InspectSlot makes,
// so pool's role needs what that read needs, EXECUTE on pg_is_in_recovery(),
// pg_current_wal_lsn() and pg_wal_lsn_diff() (PUBLIC holds it by default),
// and a read that fails refuses the drop.
//
// A publication of the name with the route's settings that publishes no
// table is refused like any other publication that is not the route's:
// DROP TABLE leaves the route's publication so, but so does an operator
// emptying it by hand, and without proof that the table is gone the drop
// cannot tell the two apart. The drops that take it are
// DropSlotOfGoneTable and DropIdleSlotOfGoneTable, under a proof that the
// table is gone, and DropSlotOfDroppedSource, under a proof that the run's
// recorded source was dropped.
func DropSlot(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, name string) error {
	return dropSlotAndPublication(ctx, cfg, pool, name, true, publicationShape.notTheRoutes)
}

// DropIdleSlot is DropSlot for a caller that must not wait out a holder: the
// slot is dropped with DROP_REPLICATION_SLOT without WAIT, so a slot a
// walsender or a backend holds when the drop reaches the server is refused
// with ErrSlotActive and left in place, publication and all. Whether the
// slot is held is judged by the server at the drop itself, not by a catalog
// read before it, so a slot that becomes held between a caller's read and
// the drop is still left alone. Everything else is as for DropSlot,
// ErrSlotDroppedPublicationLeft for a publication left after the slot's
// drop, ErrSlotDroppedConnectionNotClosed for a completed drop whose
// connection failed to close, and the refusal of a publication that
// publishes no table included.
func DropIdleSlot(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, name string) error {
	return dropSlotAndPublication(ctx, cfg, pool, name, false, publicationShape.notTheRoutes)
}

// DropSlotOfGoneTable is DropSlot for the slot and publication a live
// copy-and-swap run left on a table since dropped, named from gone's
// database, schema, and table (gone.DecodingName). It differs from DropSlot
// in one judgement alone: a publication of the name with the route's
// settings that publishes no table is taken as the route's and dropped,
// since DROP TABLE takes the table out of every publication and gone
// proves the table is gone. A publication with any other settings, or
// with a table membership that is not the route's, is refused as DropSlot
// refuses it. It is for discarding such a run (schemachange
// Runner.DiscardGone) and nothing else.
func DropSlotOfGoneTable(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, gone preflight.GoneTable) error {
	name, err := goneTableSlotName(gone)
	if err != nil {
		return err
	}
	return dropSlotAndPublication(ctx, cfg, pool, name, true, publicationShape.notTheRoutesOfGoneTable)
}

// DropIdleSlotOfGoneTable is DropIdleSlot with DropSlotOfGoneTable's one
// difference: a publication of the route's settings that publishes no
// table is dropped, since gone proves the table is gone. It is for
// discarding an unrecorded slot of such a table (schemachange
// Runner.DiscardGone) and nothing else.
func DropIdleSlotOfGoneTable(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, gone preflight.GoneTable) error {
	name, err := goneTableSlotName(gone)
	if err != nil {
		return err
	}
	return dropSlotAndPublication(ctx, cfg, pool, name, false, publicationShape.notTheRoutesOfGoneTable)
}

// DropSlotOfDroppedSource is DropSlot for the slot and publication a live
// copy-and-swap run left on a table since dropped and made again under the
// same name, named from source's database, schema, and table
// (source.DecodingName). It makes DropSlotOfGoneTable's one judgement: a
// publication of the name with the route's settings that publishes no table
// is taken as the route's and dropped. The table under the name is not the
// run's, so no GoneTable proof exists; source proves instead that no
// relation bears the OID the run's checkpoint row records as its source,
// and the source's drop is what emptied the publication. It is for
// discarding or restarting such a run (schemachange Runner.Discard and a
// restart) and nothing else.
func DropSlotOfDroppedSource(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, source preflight.DroppedSource) error {
	name, err := droppedSourceSlotName(source)
	if err != nil {
		return err
	}
	return dropSlotAndPublication(ctx, cfg, pool, name, true, publicationShape.notTheRoutesOfGoneTable)
}

// goneTableSlotName is the slot name a gone-table proof derives, refusing
// the zero proof, which names no table.
func goneTableSlotName(gone preflight.GoneTable) (string, error) {
	if gone.Database() == "" || gone.Schema() == "" || gone.Table() == "" {
		// INV: ST-6
		return "", fmt.Errorf("%w: ST-6: the gone-table proof is empty", ErrInvariantViolation)
	}
	return gone.DecodingName(), nil
}

// droppedSourceSlotName is the slot name a dropped-source proof derives,
// refusing the zero proof, which CheckSourceDropped never mints.
func droppedSourceSlotName(source preflight.DroppedSource) (string, error) {
	if source == (preflight.DroppedSource{}) {
		// INV: ST-6
		return "", fmt.Errorf("%w: ST-6: the dropped-source proof is empty", ErrInvariantViolation)
	}
	return source.DecodingName(), nil
}

// dropSlotAndPublication is the drop behind DropSlot, DropIdleSlot, and
// their gone-table forms: the slot, then the publication of the name,
// judged by judge. A slot drop that fails or is refused leaves the
// publication in place; a publication drop that fails or is refused once
// the slot is gone is ErrSlotDroppedPublicationLeft, so the caller learns
// the slot went. A replication connection that failed to close after a
// drop the catalog confirms does not stop the publication's drop; the
// close's error comes back with the outcome, as
// ErrSlotDroppedConnectionNotClosed when the drop completed.
func dropSlotAndPublication(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, name string, wait bool, judge publicationJudge) error {
	closeErr, err := dropSlot(ctx, cfg, pool, name, wait)
	if err != nil {
		return err
	}
	if err := dropOwnPublication(ctx, pool, name, judge); err != nil {
		return errors.Join(fmt.Errorf("%w: %w", ErrSlotDroppedPublicationLeft, err), closeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("drop slot %s: %w: %w", name, ErrSlotDroppedConnectionNotClosed, closeErr)
	}
	return nil
}

// dropSlot drops the engine's slot of the name and nothing else; wait says
// whether the server is to wait for a holder or refuse with ErrSlotActive.
// A slot already absent is success. err is set when the slot may still be
// there; closeErr is set, with err nil, when the catalog shows the slot
// gone but the replication connection the drop ran on failed to close.
func dropSlot(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, name string, wait bool) (closeErr, err error) {
	if !slotNamePattern.MatchString(name) {
		return nil, fmt.Errorf("%w: ST-3: %q is not an engine slot name", ErrInvariantViolation, name)
	}
	// INV: ST-3 — the slot is judged the engine's by InspectSlot's Own, the
	// one statement that spells "a logical slot of the pool's own
	// database"; it never consults the pool's search_path (CO-9), and a
	// read that fails or cannot be parsed refuses the drop.
	status, found, err := InspectSlot(ctx, pool, name)
	if err != nil {
		return nil, fmt.Errorf("drop slot %s: %w", name, err)
	}
	if !found {
		return nil, nil
	}
	if !status.Own {
		return nil, foreignSlot(name)
	}
	closeErr, err = dropReplicationSlot(ctx, cfg, pool, name, wait)
	if err != nil {
		return nil, err
	}
	// The server accepted the drop or found no slot of the name, so
	// whether the slot is gone is the catalog's to say on pool, whatever
	// became of the replication connection afterwards.
	if err := confirmSlotGone(ctx, pool, name); err != nil {
		return nil, errors.Join(err, closeErr)
	}
	return closeErr, nil
}

// confirmSlotGone re-reads the catalog after a drop the server accepted and
// refuses to report a drop while a slot of the name is still there. The
// drop's outcome is already decided on the server, so a read that fails is
// made once more on pool, which hands out another connection when the
// failure ended the first one's; a second failure is returned with the
// first.
func confirmSlotGone(ctx context.Context, pool *pgxpool.Pool, name string) error {
	_, found, err := InspectSlot(ctx, pool, name)
	if err != nil {
		var again error
		_, found, again = InspectSlot(ctx, pool, name)
		if again != nil {
			return fmt.Errorf("confirm drop of slot %s: %w", name, errors.Join(err, again))
		}
	}
	// INV: ST-3 — success means the catalog no longer shows a slot of the
	// name: the one dropped, or one made since under the name, is never
	// reported dropped.
	if found {
		return fmt.Errorf("%w: ST-3: slot %s is still present after its drop was accepted", ErrInvariantViolation, name)
	}
	return nil
}

// dropReplicationSlot issues the drop on its own replication connection,
// proven to be on pool's server first, and closes it afterwards whatever
// the outcome. With wait the server waits for a holder; without it a held
// slot is ErrSlotActive. A drop the server accepted, or found nothing to
// drop for, returns err nil and the close's failure, if any, as closeErr;
// any other outcome returns the close's failure joined into err.
func dropReplicationSlot(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, name string, wait bool) (closeErr, err error) {
	conn, err := dbconn.ConnectReplication(ctx, cfg, dbconn.WithServerSideCancel(slotCommandCancelGrace))
	if err != nil {
		return nil, fmt.Errorf("drop slot %s: %w", name, err)
	}
	if _, err := proveSameServer(ctx, conn, pool); err != nil {
		return nil, errors.Join(fmt.Errorf("drop slot %s: %w", name, err), conn.Close(context.WithoutCancel(ctx)))
	}
	// INV: ST-3 — a wait for the holder is bounded by ctx alone; ending it
	// cancels the drop on the server and is an error to the caller, not a
	// dropped slot.
	dropErr := endedByContext(ctx, pglogrepl.DropReplicationSlot(ctx, conn, name, pglogrepl.DropReplicationSlotOptions{Wait: wait}))
	if err := conn.Close(context.WithoutCancel(ctx)); err != nil {
		closeErr = fmt.Errorf("close replication connection for slot %s: %w", name, err)
	}
	switch {
	case dropErr == nil:
		return closeErr, nil
	case isSQLState(dropErr, sqlstateUndefinedObject):
		// The slot went away between the catalog read and the drop on the
		// server the proof tied the connection to; the outcome the caller
		// asked for holds.
		return closeErr, nil
	case !wait && isSQLState(dropErr, sqlstateObjectInUse):
		// INV: ST-3 — a slot held at the drop is its holder's; the server's
		// verdict at the drop itself outranks any catalog read before it.
		return nil, errors.Join(fmt.Errorf("drop slot %s: %w: %w", name, ErrSlotActive, dropErr), closeErr)
	default:
		return nil, errors.Join(fmt.Errorf("drop slot %s: %w", name, dropErr), closeErr)
	}
}

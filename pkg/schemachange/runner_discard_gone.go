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

// DiscardGone is Discard for a table that no longer exists: a run on it
// stopped, and then the table was dropped, which takes a quiesced run's
// write fence with it but leaves the shadow, a live run's slot and
// publication, and the checkpoint row. Everything is found by the table's
// names, which is all the proof carries: the table lock is keyed on them,
// the shadow's name and the slot's derive from them, and the row is keyed
// on them. Locking, release, the report, and errors are as for Discard;
// the source's name is read again under the lock, and a relation that
// bears it by then is an error wrapping preflight.ErrRelationExists,
// before anything is dropped: that table is discarded under its shape
// proof.
//
// With the lock held DiscardGone dispatches on the row:
//
//   - A row in a phase before cutover, or one a caller marked failed, is
//     discarded in the restart's order: the shadow, then the slot and
//     publication when the row names one, then the row. No fence is
//     dropped; it went with the table. The shadow is the one the row's
//     proof records: a relation under the shadow's name that is not that
//     relation, by OID, is refused as shadow-foreign-relation, and one
//     that is not a plain table owned by the role the proof records as
//     the shadow's owner is refused the same way (ST-5), before anything
//     is dropped. A shadow whose recorded owner lacks USAGE on the schema,
//     which the drop as that owner needs, is refused with a
//     *preflight.PrivilegeError naming the grant, before anything is
//     dropped. A row naming a slot other than the table's derived name
//     is refused as resume-row-mismatch before anything is dropped (ST-3).
//   - A cutover row is refused as cutover-outcome-ambiguous and nothing is
//     dropped: whether a swap committed is read from the relation bearing
//     the source's name (LK-4), and none does, so neither the shadow nor
//     a retained _old table can be proven the run's to drop. The name is
//     read again before the phase is judged, so a table made under it
//     since is the preflight.ErrRelationExists above.
//   - A row whose source, by the OID its proof records, stands under
//     another name is refused as resume-source-changed and nothing is
//     dropped: the table was renamed or moved, not dropped, and keeps
//     whatever the run left on it, an offline run's write fence included,
//     which the row is the record of (ST-2).
//   - A done row is refused as resume-row-terminal, as Discard refuses it.
//   - No row: a slot and publication of the derived names are dropped as
//     Discard drops an unrecorded one, as the orphan reaper would. A
//     relation under the shadow's name is refused as shadow-unrecorded
//     before anything is dropped: with neither the source nor a row, no
//     owner or OID says it is the run's shadow. Nothing found is the zero
//     Discarded with Schema and Table set, whose Nothing is true.
//
// DROP TABLE leaves the run's publication publishing no table. The slot
// and publication are dropped through decode.DropSlotOfGoneTable (a row's)
// and decode.DropIdleSlotOfGoneTable (no row's), the only drops that take
// such a publication as the route's, on gone's proof that the table is
// gone; every other drop, the reaper's and the restart's included, refuses
// it.
//
// A discard that would drop a slot refuses a proof that did not verify
// replication access, before dropping anything, with an error wrapping
// preflight.ErrCopySwapProofMismatch.
//
// The shadow drop is the one ACCESS EXCLUSIVE request, and it locks the
// shadow alone, so it requests its lock at once under RunOptions.Shadow's
// lock timeout, as Discard's shadow drop does, without the wait outside the
// lock queue Discard makes before taking a fence off a table that stands.
func (r *Runner) DiscardGone(ctx context.Context, pool *pgxpool.Pool, gone preflight.GoneTable) (Discarded, error) {
	if gone.Database() == "" || gone.Schema() == "" || gone.Table() == "" {
		// INV: ST-6
		return Discarded{}, refuse(CauseProofEmpty, nil, "gone-table proof is empty")
	}
	if pool == nil {
		return Discarded{}, fmt.Errorf("%w: a discard requires a pool", ErrInvariantViolation)
	}
	return r.underDiscardLock(ctx, gone.Schema(), gone.Table(), func(lock *dbconn.TableLockSession) (Discarded, error) {
		return r.discardGone(ctx, pool, lock, gone)
	})
}

// discardGone reads the table's row under the lock and discards what it
// records, or what no row records, reporting what it dropped beside any
// error.
func (r *Runner) discardGone(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, gone preflight.GoneTable) (Discarded, error) {
	none := Discarded{Schema: gone.Schema(), Table: gone.Table()}
	if err := r.store.Ensure(ctx); err != nil {
		return none, err
	}
	cp, err := r.store.Inspect(ctx, gone.Schema(), gone.Table())
	switch {
	case errors.Is(err, checkpoint.ErrNotFound):
		return r.discardGoneLeftovers(ctx, pool, lock, gone)
	case err != nil:
		return none, err
	case cp.Phase == checkpoint.PhaseDone:
		return none, refuse(CauseResumeTerminal, nil, "checkpoint row for %s.%s is in phase %s: the change it records completed, so there is no run to discard", cp.Schema, cp.Table, cp.Phase)
	default:
		return r.discardGoneRun(ctx, pool, lock, gone, cp)
	}
}

// discardGoneRun discards the run the row cp records on a table since
// dropped, and reports what it dropped.
func (r *Runner) discardGoneRun(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, gone preflight.GoneTable, cp checkpoint.Checkpoint) (Discarded, error) {
	discarded := Discarded{Schema: cp.Schema, Table: cp.Table}
	proof, err := goneRowProof(gone, cp)
	if err != nil {
		return discarded, err
	}
	found, shadowOID, err := r.findGoneLeftovers(ctx, pool, lock, gone, proof.SourceOID)
	if err != nil {
		return discarded, err
	}
	if cp.Phase == checkpoint.PhaseCutover {
		// INV: LK-4 — a swap's outcome is read from the relation bearing
		// the source's name, and none does, so it is never assumed.
		return discarded, refuse(CauseOutcomeAmbiguous, nil, "checkpoint row for %s.%s is in phase %s and nothing bears the name %s.%s, so the catalog cannot say whether the swap committed; the shadow, any retained %s, and the row are left for an operator to read", cp.Schema, cp.Table, cp.Phase, cp.Schema, cp.Table, OldName(cp.Schema, cp.Table))
	}
	if found.source != "" {
		// INV: ST-2 — the source was renamed or moved, not dropped, so a
		// quiesced run's fence still stands on it; the row that records
		// the fence is never deleted while it does.
		return discarded, refuse(CauseResumeSourceChanged, nil, "%s.%s no longer exists but the run's source, relation %d, is now %s and keeps whatever the run left on it; rename it back to %s.%s and discard it as a table that exists", cp.Schema, cp.Table, proof.SourceOID, found.source, cp.Schema, cp.Table)
	}
	if found.shadow && shadowOID != proof.ShadowOID {
		// INV: ST-5 — the shadow dropped is the relation the row's proof
		// records, never another wearing its name.
		return discarded, refuse(CauseForeignRelation, nil, "%s.%s is relation %d, the checkpoint row's run built shadow %d", gone.Schema(), proof.ShadowTable, shadowOID, proof.ShadowOID)
	}
	if cp.SlotName != "" {
		if err := requireReplication(gone, found); err != nil {
			return discarded, err
		}
	}
	if found.shadow {
		// INV: ST-6 — the drop runs as the shadow's recorded owner, whose
		// access is proven before the first drop.
		if err := preflight.CheckShadowOwnerUsage(ctx, pool, proof.ShadowFidelity.Owner, gone.Schema(), gone.Table()); err != nil {
			return discarded, err
		}
		if err := dropRecordedShadow(ctx, pool, lock, proof, r.opts.Shadow); err != nil {
			return discarded, err
		}
		discarded.Shadow = proof.ShadowTable
	}
	if cp.SlotName != "" {
		// INV: ST-3 — the publication DROP TABLE emptied is taken as the
		// route's only because gone proves the table is gone, and
		// goneRowProof has held the row's slot name to gone's derived one.
		if err := decode.DropSlotOfGoneTable(ctx, r.cfg, pool, gone); err != nil {
			return discarded, err
		}
		discarded.Slot, discarded.Publication = found.names(gone)
	}
	if err := r.store.Delete(ctx, lock, cp.Schema, cp.Table, cp.Identity()); err != nil {
		return discarded, fmt.Errorf("discard checkpoint row for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	discarded.RowPhase = cp.Phase
	return discarded, nil
}

// goneRowProof refuses, before anything is dropped, a row that is not the
// gone table's run or whose swap cannot be judged without the table, and
// returns the shadow proof the row carries otherwise.
func goneRowProof(gone preflight.GoneTable, cp checkpoint.Checkpoint) (Proof, error) {
	// INV: ST-3 — a discard drops only the table's own slot.
	if cp.SlotName != "" && cp.SlotName != gone.DecodingName() {
		return Proof{}, refuse(CauseResumeRowMismatch, nil, "checkpoint row for %s.%s names slot %s, the table's derived name is %s; a discard drops only the table's own slot", cp.Schema, cp.Table, cp.SlotName, gone.DecodingName())
	}
	proof, err := rowProof(cp)
	if err != nil {
		return Proof{}, err
	}
	// INV: ST-2 — the row describes the shadow of this table's name, by a
	// relation and an owner the drop can check it against.
	if proof.ShadowTable != ShadowName(gone.Schema(), gone.Table()) {
		return Proof{}, refuse(CauseResumeRowMismatch, nil, "checkpoint row for %s.%s carries a shadow proof for %s, not the table's derived shadow name %s", cp.Schema, cp.Table, proof.ShadowTable, ShadowName(gone.Schema(), gone.Table()))
	}
	if proof.ShadowOID == 0 {
		return Proof{}, refuse(CauseResumeRowMismatch, nil, "checkpoint row for %s.%s carries a shadow proof that names no shadow relation", cp.Schema, cp.Table)
	}
	if proof.ShadowFidelity.Owner == "" {
		return Proof{}, refuse(CauseResumeRowMismatch, nil, "checkpoint row for %s.%s carries a shadow proof that names no shadow owner", cp.Schema, cp.Table)
	}
	return proof, nil
}

// discardGoneLeftovers drops what a run on a table since dropped left that
// no checkpoint row records: a slot and publication of the table's derived
// names, as the reaper drops an orphan. A relation under the shadow's name
// is refused: nothing says whose it is.
func (r *Runner) discardGoneLeftovers(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, gone preflight.GoneTable) (Discarded, error) {
	discarded := Discarded{Schema: gone.Schema(), Table: gone.Table()}
	found, shadowOID, err := r.findGoneLeftovers(ctx, pool, lock, gone, 0)
	if err != nil {
		return discarded, err
	}
	if found.shadow {
		// INV: ST-2 — with neither the source nor a row, no owner or OID
		// proves the relation is the run's shadow, so it is not dropped.
		return discarded, refuse(CauseShadowUnrecorded, nil, "%s.%s no longer exists and relation %d bears its shadow's name %s with no checkpoint row; nothing records which run built it, so the discard leaves it to be dropped by hand", gone.Schema(), gone.Table(), shadowOID, ShadowName(gone.Schema(), gone.Table()))
	}
	if err := requireReplication(gone, found); err != nil {
		return discarded, err
	}
	if err := r.refuseUndroppableOrphan(ctx, gone, found); err != nil {
		return discarded, err
	}
	if found.slot || found.publication {
		dropGone := func(ctx context.Context) error {
			return decode.DropIdleSlotOfGoneTable(ctx, r.cfg, pool, gone)
		}
		if err := r.discardOrphanSlot(ctx, gone, dropGone); err != nil {
			return discarded, err
		}
		discarded.Slot, discarded.Publication = found.names(gone)
	}
	return discarded, nil
}

// findGoneLeftovers reads what stands under the gone table's derived names
// — the shadow and its OID, the publication, and the slot — in one bounded
// read-only transaction that confirms the table lock (LK-1) and reads the
// source's name again: a relation bearing it is a table to discard under
// its shape proof, not this one. Under the lock no run on the table can
// make or drop any of them. A row's discard passes the source OID its
// proof records, and found.source names the relation of that OID when one
// still stands under another name; the no-row discard has no OID and
// passes 0, which no relation bears.
func (r *Runner) findGoneLeftovers(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, gone preflight.GoneTable, recordedSource uint32) (leftovers, uint32, error) {
	found, shadowOID, err := r.findGoneRelations(ctx, pool, lock, gone, recordedSource)
	if err != nil {
		return leftovers{}, 0, err
	}
	found, err = readLeftoverSlot(ctx, pool, gone.DecodingName(), found)
	if err != nil {
		return leftovers{}, 0, err
	}
	return found, shadowOID, nil
}

// findGoneRelations reads the source's name, the relation of the recorded
// source OID, the shadow, and the publication.
func (r *Runner) findGoneRelations(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, gone preflight.GoneTable, recordedSource uint32) (leftovers, uint32, error) {
	schema, table := gone.Schema(), gone.Table()
	ctx, stop := lock.Bind(ctx)
	defer stop()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return leftovers{}, 0, fmt.Errorf("begin leftover read for %s.%s: %w", schema, table, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if err := setBudgets(ctx, tx, r.opts.Shadow); err != nil {
		return leftovers{}, 0, err
	}
	if err := pinCatalogSearchPath(ctx, tx); err != nil {
		return leftovers{}, 0, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return leftovers{}, 0, lockLossCause(lock, err)
	}
	sourceOID, sourceFound, err := lookupRelation(ctx, tx, schema, table)
	if err != nil {
		return leftovers{}, 0, err
	}
	if sourceFound {
		return leftovers{}, 0, fmt.Errorf("%w: %s.%s is relation %d again; discard it as a table that exists", preflight.ErrRelationExists, schema, table, sourceOID)
	}
	var found leftovers
	movedSchema, movedName, moved, err := lookupRelationName(ctx, tx, recordedSource)
	if err != nil {
		return leftovers{}, 0, err
	}
	if moved {
		found.source = pgx.Identifier{movedSchema, movedName}.Sanitize()
	}
	shadowOID, shadowFound, err := lookupRelation(ctx, tx, schema, ShadowName(schema, table))
	if err != nil {
		return leftovers{}, 0, err
	}
	found.shadow = shadowFound
	if err := tx.QueryRow(ctx, publicationPresentSQL, gone.DecodingName()).Scan(&found.publication); err != nil {
		return leftovers{}, 0, fmt.Errorf("read publication %s: %w", gone.DecodingName(), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return leftovers{}, 0, fmt.Errorf("commit leftover read for %s.%s: %w", schema, table, err)
	}
	return found, shadowOID, nil
}

// dropRecordedShadow drops the shadow the row's proof records, with the
// source gone: in one bounded transaction under SET LOCAL ROLE of the
// shadow's recorded owner and only while the caller holds the table lock,
// once the relation under the shadow's name is confirmed, inside the same
// transaction, to be a plain table owned by that role and to be the
// relation the proof records by OID (ST-5). It drops without CASCADE, as
// DropShadow does. A missing shadow is ErrShadowNotFound.
func dropRecordedShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, proof Proof, opts Options) error {
	if err := opts.validate(); err != nil {
		return err
	}
	if err := requireTableLock(lock, proof.Schema, proof.SourceTable); err != nil {
		return err
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	if err := dropRecordedShadowTx(ctx, pool, lock, proof, opts); err != nil {
		return lockLossCause(lock, err)
	}
	return nil
}

func dropRecordedShadowTx(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, proof Proof, opts Options) error {
	schema, shadow, owner := proof.Schema, proof.ShadowTable, proof.ShadowFidelity.Owner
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
	if err := setSession(ctx, tx, schema, owner, opts); err != nil {
		return err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return err
	}
	oid, err := resolveShadow(ctx, tx, schema, shadow, owner)
	if err != nil {
		return err
	}
	if oid != proof.ShadowOID {
		// INV: ST-5
		return refuse(CauseForeignRelation, nil, "%s.%s is relation %d, the checkpoint row's run built shadow %d", schema, shadow, oid, proof.ShadowOID)
	}
	if _, err := tx.Exec(ctx, "DROP TABLE "+pgx.Identifier{schema, shadow}.Sanitize()); err != nil {
		return fmt.Errorf("drop shadow %s.%s: %w", schema, shadow, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit shadow drop: %w", err)
	}
	return nil
}

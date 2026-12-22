package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
)

// Discarded is what one Runner.Discard dropped for a table. Each field
// names a leftover the call found and dropped; an empty or false field is
// a kind of leftover it found none of. Nothing reports a call that found
// nothing to discard.
type Discarded struct {
	// Schema and Table name the table whose run was discarded.
	Schema, Table string
	// RowPhase is the phase of the checkpoint row the call deleted, the
	// zero Phase when no row recorded a run.
	RowPhase checkpoint.Phase
	// Shadow is the name of the shadow table dropped.
	Shadow string
	// Slot and Publication name the logical replication slot and the
	// publication dropped: the hold a live run keeps on the source.
	Slot, Publication string
	// WriteFence reports that the write fence was taken off the source:
	// the hold a quiesced run keeps on it.
	WriteFence bool
	// SourceReplaced reports that the run's source had been dropped and a
	// table made under its name: no relation bears the source OID the
	// row's shadow proof records, so the run's slot and the publication
	// the source's drop emptied are dropped together. It is set once the
	// discard has judged the row, before it drops anything, and is not a
	// leftover (Nothing ignores it).
	SourceReplaced bool
}

// Nothing reports that the call found nothing to discard: no checkpoint
// row, no shadow, no slot or publication, no write fence. It is the
// answer to a discard called again after one that completed.
func (d Discarded) Nothing() bool {
	return d.RowPhase == 0 && d.Shadow == "" && d.Slot == "" && d.Publication == "" && !d.WriteFence
}

// Discard ends the copy-and-swap run on the shape's table without running
// the change: whatever a stopped run left — the shadow, its hold on the
// source (a live run's replication slot and publication, or a quiesced
// run's write fence), and its checkpoint row — is dropped, and the table
// is left as if no run had started. It takes the table's lock the way Run
// does and never waits for it: a run in progress holds the lock for as
// long as it runs, so Discard is refused with the
// *dbconn.TableLockHeldError naming the holder and touches nothing. A
// caller that means to cancel a run in progress stops that run first,
// then discards.
//
// With the lock held the row is read and the leftovers found from the
// catalog. The reading that finds them reads the table's name again: no
// relation under it is refused as cutover-relation-replaced wrapping
// preflight.ErrTableNotFound, since the table was dropped after the proof
// and is DiscardGone's, and a relation other than the one the shape was
// proven on, by OID, is refused with the same cause, both before anything
// is dropped (ST-6). DiscardByName proves the name again for both. The
// name is read before the row is, so a cutover row whose swap committed,
// discarded under a shape proven before the swap, is refused this way
// rather than as restart-swap-committed. Then Discard dispatches on the
// row:
//
//   - A row in a phase before its swap committed, or a row a caller
//     marked failed, is discarded as RunOptions.Restart discards it — the
//     shadow first, then the slot or the fence, then the row — so a
//     discard that stops partway leaves a row that still records what
//     stands, and a second Discard finishes it. The slot is dropped with
//     decode.DropSlot, which waits for a walsender holding it, bounded
//     only by ctx, so a caller passes a deadline. A row naming a slot
//     other than the table's derived name is refused as
//     resume-row-mismatch before anything is dropped (ST-3).
//   - A cutover row is answered by the catalog first (LK-4): a swap that
//     committed is refused as restart-swap-committed, and nothing is
//     dropped — the shadow already bears the source's name and the source
//     is the retained table under its derived _old name, so the change is
//     past the point of discarding; a Run of the same statement finishes
//     it. A swap that rolled back is discarded like any other stopped run.
//   - A done row records a change that completed and is refused as
//     resume-row-terminal: there is no run to discard.
//   - No row: a shadow, a write fence, or a slot and publication of the
//     table's derived names that no row records are dropped, the shadow
//     and the fence first. The slot is dropped as the orphan reaper drops
//     one (checkpoint.Store.ReapOrphanSlots): under the engine's lock on
//     its name, only once a read of every table's rows shows that no
//     row in a non-terminal phase names it, and without waiting for a
//     holder. The slot's name is a hash of the table's, so another
//     table's run can own a slot of the same name; that slot is refused
//     as resume-slot-foreign and left. A held slot is refused with an
//     error wrapping decode.ErrSlotActive and left; a slot of the name
//     that is not this database's logical slot is not the engine's and is
//     left. Both refusals are first judged before anything is dropped,
//     from the catalog reading that found the leftovers and a read of
//     every table's rows, so a slot another table's row names or a
//     process holds when the discard starts is refused with the shadow
//     and the fence still standing. Those readings are not under the
//     slot's lock, so both are judged again at the slot: a row saved or a
//     holder attached in between is refused there, after the shadow and
//     the fence are gone, and reported beside them. Nothing found is the
//     zero Discarded with Schema and Table set, whose Nothing is true,
//     and no error.
//
// The shadow drop and the write fence removal each take ACCESS EXCLUSIVE
// on their relation under RunOptions.Shadow's lock timeout. The fence
// removal first waits outside the lock queue, for at most that lock
// timeout, while a reader or writer holds the source, as each cutover
// attempt does, so the lock is never requested while a holder the wait
// saw still holds the table, and the application's queries do not queue
// behind the request: a holder that outlasts the wait stops the discard,
// before the fence's lock is requested, with the
// *executor.LingeringHolderError naming it (executor.OutcomeCode reports
// budget-lock-exceeded), beside the shadow already dropped, and the fence
// and the row stand. The shadow drop locks the shadow alone, which no
// application reads, so it requests its lock at once, and a session
// holding the shadow past the lock timeout stops the discard with the
// server's lock_timeout error (SQLSTATE 55P03) and nothing dropped. A drop
// whose request waits out the lock timeout, the shadow's or the fence's,
// returns that server error beside an *executor.BudgetError on the lock,
// whose code is budget-lock-exceeded too. Any other lock wait inside the
// discard that runs out, such as a checkpoint table read under the pool's
// session lock_timeout, is typed the same way, and the BudgetError's
// Budget is always RunOptions.Shadow's lock timeout. Either way a second
// Discard finishes the job once the holder is gone.
//
// A slot is dropped over a replication connection, so a discard that
// finds one refuses a shape whose privilege proof did not verify
// replication access, before dropping anything, with an error wrapping
// preflight.ErrCopySwapProofMismatch. The shadow is dropped as the
// table's owner, so a discard that finds one refuses an owner without
// USAGE on the table's schema, before dropping anything, with the
// *preflight.PrivilegeError naming the owner and the grant
// (preflight.CheckCopySwapOwnerUsage); it asks the owner for nothing
// more, since a discard creates nothing. A live run's row whose
// publication is in a shape the slot's drop would refuse once the slot is
// gone, such as one emptied by hand while the run's source stands, is
// refused as resume-publication-foreign before anything is dropped,
// wrapping the *decode.ForeignStateError that names it; the operator drops
// or alters the publication and discards again. A publication of the
// route's settings that the source's own drop emptied is taken with the
// slot instead: when no relation bears the source OID the row's shadow
// proof records, the table under the name was made again after the run
// stopped, and Discarded.SourceReplaced is set. Such a run's shadow is
// dropped like any other, and it may hold the only copy of the old
// table's rows, so rename it first to keep them. Discard writes the
// checkpoint table into existence as Run does (checkpoint.Store.Ensure).
// An error is returned beside what the call dropped before it, with
// Schema and Table set: each leftover whose drop finished is named, and
// one whose drop the error interrupted is not, though part of it may be
// gone (a slot dropped before its publication). RowPhase is set only once
// the row is deleted.
// A lost table lock is reported as shadow-lock-lost, and a nil pool as
// ErrInvariantViolation before the lock is taken.
//
// The table lock is released before Discard returns. A release that fails
// after a discard that completed is returned as ErrLockReleaseFailed
// wrapping the release's error, beside a Discarded that names everything
// dropped: the discard is done and only the release failed. A release
// that fails after a discard that itself failed is joined with that
// error without the sentinel. The lock is a session-level advisory lock:
// the release closes the lock's session whether or not its unlock
// succeeded, and PostgreSQL lets go of a session's advisory locks when
// the session ends, so the lock is free once the server sees the session
// gone; until then another Discard or Run of the table is refused with
// the *dbconn.TableLockHeldError, never left waiting.
func (r *Runner) Discard(ctx context.Context, pool *pgxpool.Pool, shape preflight.CopySwapShape) (discarded Discarded, err error) {
	if err := checkProof(shape); err != nil {
		return Discarded{}, err
	}
	if pool == nil {
		return Discarded{}, fmt.Errorf("%w: a discard requires a pool", ErrInvariantViolation)
	}
	return r.underDiscardLock(ctx, shape.Schema(), shape.Table(), func(lock *dbconn.TableLockSession) (Discarded, error) {
		return r.discard(ctx, pool, lock, shape)
	})
}

// underDiscardLock runs discard under the table's lock, taken by the
// table's names and released before it returns, as Discard documents for
// both kinds of discard.
func (r *Runner) underDiscardLock(ctx context.Context, schema, table string, discard func(*dbconn.TableLockSession) (Discarded, error)) (discarded Discarded, err error) {
	// INV: LK-1 — the discard holds the run's lock, so it cannot overlap a
	// run on the table; a held lock is refused at once, never waited for.
	lock, err := dbconn.AcquireTableLock(ctx, r.cfg, schema, table)
	if err != nil {
		return Discarded{}, fmt.Errorf("discard %s.%s: %w", schema, table, err)
	}
	defer func() {
		// As Run's release: a lost lock closes its own session, and the
		// release outlives the caller's context but is bounded.
		if lock.Err() == nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout)
			defer cancel()
			err = joinDiscardRelease(err, schema, table, lock.Release(releaseCtx))
		}
	}()
	discarded, err = discard(lock)
	if err != nil {
		return discarded, lockLossCause(lock, r.lockBudgetStop(fmt.Errorf("discard %s.%s: %w", schema, table, err)))
	}
	return discarded, nil
}

// lockBudgetStop gives a discard whose drop waited out RunOptions.Shadow's
// lock timeout (the server's lock_timeout error, SQLSTATE 55P03) the typed
// answer a native step's lock wait gets: an *executor.BudgetError on the
// lock, whose code (executor.OutcomeCode) is budget-lock-exceeded, the code
// the fence removal's lingering-holder stop already reports. The server's
// error stays reachable beside it and through the BudgetError's Unwrap.
// Any lock wait inside the discard that ran out is typed this way, and
// Budget is always RunOptions.Shadow's lock timeout. Any other error is
// returned as it is.
func (r *Runner) lockBudgetStop(err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != codeLockNotAvailable {
		return err
	}
	budget := executor.NewBudgetError(executor.CauseLock, r.opts.Shadow.lockTimeout(), 1, pgErr)
	return fmt.Errorf("%w: %w", err, budget)
}

// ErrLockReleaseFailed reports a Runner.Discard that completed — everything
// its Discarded names is dropped, and nothing it found is left — whose
// release of the table lock afterwards failed. It wraps the release's own
// error. A discard that itself failed returns its own error joined with
// the release's, without this sentinel, so errors.Is(err,
// ErrLockReleaseFailed) never makes a partial discard read as complete.
// Nor does a release that found the lock no longer held: the exclusion
// the drops relied on had lapsed, so that release is reported as the
// dbconn.ErrInvariantViolation it is, without this sentinel.
var ErrLockReleaseFailed = errors.New("discard completed; releasing the table lock failed")

// joinDiscardRelease folds the table lock's release error into the
// discard's outcome: a release failure after a discard that completed is
// ErrLockReleaseFailed, unless the release found the lock not held, and
// one after a discard that failed is joined with the discard's error as
// it stands.
func joinDiscardRelease(discardErr error, schema, table string, releaseErr error) error {
	if releaseErr == nil {
		return discardErr
	}
	released := fmt.Errorf("release table lock for %s.%s: %w", schema, table, releaseErr)
	if discardErr != nil {
		return errors.Join(discardErr, released)
	}
	// INV: LK-1 — a lock not held at the release means the discard's drops
	// may have run without the exclusion, which is not a completed discard.
	if errors.Is(releaseErr, dbconn.ErrInvariantViolation) {
		return fmt.Errorf("discard %s.%s: %w", schema, table, released)
	}
	return fmt.Errorf("discard %s.%s: %w: %w", schema, table, ErrLockReleaseFailed, releaseErr)
}

// discard reads the table's row under the lock and discards what it
// records, or what no row records, reporting what it dropped beside any
// error.
func (r *Runner) discard(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, shape preflight.CopySwapShape) (Discarded, error) {
	none := Discarded{Schema: shape.Schema(), Table: shape.Table()}
	if err := r.store.Ensure(ctx); err != nil {
		return none, err
	}
	cp, err := r.store.Inspect(ctx, shape.Schema(), shape.Table())
	switch {
	case errors.Is(err, checkpoint.ErrNotFound):
		return r.discardLeftovers(ctx, pool, lock, shape)
	case err != nil:
		return none, err
	case cp.Phase == checkpoint.PhaseDone:
		return none, refuse(CauseResumeTerminal, nil, "checkpoint row for %s.%s is in phase %s: the change it records completed, so there is no run to discard", cp.Schema, cp.Table, cp.Phase)
	default:
		return r.discardStoppedRun(ctx, pool, lock, shape, cp)
	}
}

// discardStoppedRun discards the run the row cp records, as a restart
// discards it, and reports what it dropped.
func (r *Runner) discardStoppedRun(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, shape preflight.CopySwapShape, cp checkpoint.Checkpoint) (Discarded, error) {
	discarded := Discarded{Schema: cp.Schema, Table: cp.Table}
	// The leftovers are read first: that read refuses a shape whose table
	// is no longer the one proven, before the row is judged against it.
	found, err := r.findLeftovers(ctx, pool, lock, shape)
	if err != nil {
		return discarded, err
	}
	drop, err := r.checkDiscardable(ctx, pool, lock, shape, cp)
	if err != nil {
		return discarded, err
	}
	discarded.SourceReplaced = drop.droppedSource != nil
	// The hold is the one the row records, as discardHold releases it.
	if cp.SlotName != "" {
		if err := requireReplication(shape, found); err != nil {
			return discarded, err
		}
	}
	if err := requireOwnerUsage(ctx, pool, shape, found); err != nil {
		return discarded, err
	}
	done, err := r.discardRecorded(ctx, pool, lock, shape, cp, drop, r.removeFenceOutsideQueue)
	if done.shadow && found.shadow {
		discarded.Shadow = ShadowName(shape.Schema(), shape.Table())
	}
	if done.hold && cp.SlotName == "" {
		discarded.WriteFence = found.fence
	}
	if done.hold && cp.SlotName != "" {
		discarded.Slot, discarded.Publication = found.names(shape)
	}
	if done.row {
		discarded.RowPhase = cp.Phase
	}
	return discarded, err
}

// discardLeftovers drops what a run left that no checkpoint row records:
// the shadow and the write fence as a restart drops them, and a slot and
// publication of the table's derived names as the reaper drops an orphan.
// It reports what it dropped beside any error.
func (r *Runner) discardLeftovers(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, shape preflight.CopySwapShape) (Discarded, error) {
	discarded := Discarded{Schema: shape.Schema(), Table: shape.Table()}
	found, err := r.findLeftovers(ctx, pool, lock, shape)
	if err != nil {
		return discarded, err
	}
	if err := requireReplication(shape, found); err != nil {
		return discarded, err
	}
	if err := requireOwnerUsage(ctx, pool, shape, found); err != nil {
		return discarded, err
	}
	if err := r.refuseUndroppableOrphan(ctx, shape, found); err != nil {
		return discarded, err
	}
	if found.publication {
		checked := decode.CheckPublicationDroppable(ctx, pool, shape.DecodingName())
		if err := requireDroppablePublication(shape.Schema(), shape.Table(), shape.DecodingName(), checked); err != nil {
			return discarded, err
		}
	}
	if found.shadow {
		if err := r.discardShadow(ctx, pool, lock, shape); err != nil {
			return discarded, err
		}
		discarded.Shadow = ShadowName(shape.Schema(), shape.Table())
	}
	if found.fence {
		if err := r.removeFenceOutsideQueue(ctx, pool, lock, shape); err != nil {
			return discarded, err
		}
		discarded.WriteFence = true
	}
	if found.slot || found.publication {
		dropIdle := func(ctx context.Context) error {
			return decode.DropIdleSlot(ctx, r.cfg, pool, shape.DecodingName())
		}
		if err := r.discardOrphanSlot(ctx, shape, dropIdle); err != nil {
			return discarded, err
		}
		discarded.Slot, discarded.Publication = found.names(shape)
	}
	return discarded, nil
}

// discardOrphanSlot drops the slot and publication of the table's derived
// name that no checkpoint row records, the way the reaper drops an orphan:
// under the engine's lock on the slot's name, after reading every table's
// rows again for one that names it, and without waiting for a holder.
// dropIdle is the drop itself, run under the slot's lock: decode.DropIdleSlot
// for a table that stands, decode.DropIdleSlotOfGoneTable for one proven
// gone, the only drop that takes the publication DROP TABLE emptied.
func (r *Runner) discardOrphanSlot(ctx context.Context, shape discardTable, dropIdle func(context.Context) error) error {
	name := shape.DecodingName()
	return r.store.WithSlotLock(ctx, r.cfg, name, func(ctx context.Context) error {
		cp, err := r.store.Inspect(ctx, shape.Schema(), shape.Table())
		switch {
		case errors.Is(err, checkpoint.ErrNotFound):
		case err != nil:
			return err
		default:
			// INV: ST-3 — a slot a row names is the row's; the table lock
			// keeps any run from saving one, so a row here is a write
			// that bypassed the lock.
			return fmt.Errorf("%w (ST-3): a checkpoint row for %s.%s in phase %s appeared while the discard held the table lock", ErrInvariantViolation, cp.Schema, cp.Table, cp.Phase)
		}
		owned, err := r.store.LiveRowNamesSlot(ctx, name)
		if err != nil {
			return err
		}
		if owned {
			// INV: ST-3 — the slot's name is a hash, so another table's
			// run can own the same name; a slot a live row of any table
			// names is that run's and is left, as the reaper leaves it.
			return foreignOrphanSlot(shape)
		}
		// INV: ST-3 — an unrecorded slot is dropped only while no process
		// holds it; a held slot is its holder's and is left as found.
		if err := dropIdle(ctx); err != nil {
			return fmt.Errorf("discard unrecorded slot %s: %w", name, err)
		}
		return nil
	})
}

// refuseUndroppableOrphan refuses, before anything is dropped, a slot or
// publication of the table's derived name that discardOrphanSlot would
// refuse: one another table's live row names, or a slot a process holds.
// Both readings are taken without the slot's lock, so they only keep a
// refusal the catalog already shows from arriving after the shadow and
// the fence are gone; discardOrphanSlot still judges both again, the row
// under the slot's lock and the holder at the drop itself, so a row saved
// or a holder attached after this check is refused there.
func (r *Runner) refuseUndroppableOrphan(ctx context.Context, shape discardTable, found leftovers) error {
	if !found.slot && !found.publication {
		return nil
	}
	name := shape.DecodingName()
	owned, err := r.store.LiveRowNamesSlot(ctx, name)
	if err != nil {
		return err
	}
	if owned {
		// INV: ST-3 — another table's live row names the slot: it is that
		// run's, and the discard drops nothing of this table's either.
		return foreignOrphanSlot(shape)
	}
	if found.held {
		// INV: ST-3 — a held slot is its holder's; the discard refuses it
		// and drops nothing, rather than drop the shadow and stop at it.
		return fmt.Errorf("discard unrecorded slot %s: %w: held by backend %d", name, decode.ErrSlotActive, found.holder)
	}
	return nil
}

// foreignOrphanSlot is the resume-slot-foreign refusal of a slot of the
// table's derived name that another table's live row names.
func foreignOrphanSlot(shape discardTable) error {
	name := shape.DecodingName()
	foreign := &decode.ForeignStateError{Object: decode.ForeignObjectSlot, Name: name,
		Detail: "a checkpoint row of another table names it"}
	return refuse(CauseResumeSlotForeign, []error{foreign}, "slot %s of %s.%s's derived name is another table's run's", name, shape.Schema(), shape.Table())
}

// requireReplication refuses a discard that would drop a slot under a
// proof that did not verify replication access: the drop runs on a
// replication connection, and refusing first keeps a discard from
// dropping the shadow and then stopping at the slot.
func requireReplication(shape discardTable, found leftovers) error {
	if !found.slot || shape.LogicalDecoding() {
		return nil
	}
	return fmt.Errorf("%w: discarding %s.%s drops replication slot %s, but the proof the discard was handed did not verify replication access", preflight.ErrCopySwapProofMismatch, shape.Schema(), shape.Table(), shape.DecodingName())
}

// requireDroppablePublication refuses, as resume-publication-foreign, a
// discard or restart of schema.table that would drop slot name and then
// meet a publication of the same name the slot's drop refuses. checked is
// the publication's reading, made as that drop judges it: one that
// publishes no table is refused by decode.CheckPublicationDroppable and
// taken by decode.CheckPublicationDroppableOfDroppedSource. The
// publication is read by the slot's name, the one the drop judges.
// Refusing first keeps the call from dropping the shadow and the slot and
// then stopping at the publication, which every later call would meet
// again. The reading is not under the slot's lock, so a publication
// altered after it is still judged at the drop.
func requireDroppablePublication(schema, table, name string, checked error) error {
	if _, foreign := errors.AsType[*decode.ForeignStateError](checked); foreign {
		// INV: ST-3 — a publication whose shape is not the route's (one
		// table, every operation, no filter) is not dropped; nothing else
		// is dropped before it is resolved.
		return refuse(CauseResumePublicationForeign, []error{checked},
			"publication %s of %s.%s's run is not one the engine drops; nothing was dropped: drop it with DROP PUBLICATION %s, then retry",
			name, schema, table, pgx.Identifier{name}.Sanitize())
	}
	return checked
}

// requireOwnerUsage refuses a discard that would drop a shadow its owner
// cannot reach: the drop runs as the table's owner and names the shadow
// through its schema, which needs the owner's USAGE there, and refusing
// first keeps the drop from failing with permission denied once the
// discard has started. A discard that finds no shadow drops nothing as
// the owner and is not asked.
func requireOwnerUsage(ctx context.Context, pool *pgxpool.Pool, shape preflight.CopySwapShape, found leftovers) error {
	if !found.shadow {
		return nil
	}
	// INV: ST-6 — the owner's access is proven before the first drop.
	return preflight.CheckCopySwapOwnerUsage(ctx, pool, shape)
}

// discardTable is what a discard reads from either proof it takes: the
// preflight.CopySwapShape of a table that stands, or the
// preflight.GoneTable of one since dropped. Both derive the slot and
// publication name from the table's names alone.
type discardTable interface {
	Schema() string
	Table() string
	DecodingName() string
	LogicalDecoding() bool
}

// leftovers is what the catalog shows under the names a run on the table
// makes: the shadow, the write fence on the source, and the slot and
// publication of the table's derived decoding name. held reports that a
// process held the slot when it was read, and holder names that process.
type leftovers struct {
	shadow, fence, slot, publication bool
	held                             bool
	holder                           int32
	// source is, for a discard of a table no name binds, the qualified
	// name the run's recorded source now bears, empty when it was dropped.
	source string
}

// names returns the slot and publication names found, empty for each the
// catalog does not show.
func (l leftovers) names(shape discardTable) (slot, publication string) {
	if l.slot {
		slot = shape.DecodingName()
	}
	if l.publication {
		publication = shape.DecodingName()
	}
	return slot, publication
}

// writeFencePresentSQL reports whether the source carries a trigger under
// the fence's name, of whatever shape: the drop removes it by name. Every
// catalog name is qualified (CO-9).
const writeFencePresentSQL = `
SELECT EXISTS (
	SELECT 1
	FROM pg_catalog.pg_trigger tg
	JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tg.tgrelid
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	WHERE n.nspname OPERATOR(pg_catalog.=) $1
	  AND c.relname OPERATOR(pg_catalog.=) $2
	  AND tg.tgname OPERATOR(pg_catalog.=) $3
	  AND NOT tg.tgisinternal
)`

// WriteFencePresent reports whether schema.table carries a trigger under
// the write fence's name, of whatever shape: what a discard takes off the
// table, and what a status reader shows as the fence a stopped run left.
// A trigger of that name that is disabled, or enabled for origin sessions
// only, is present; [WriteFenceStands] is the read that answers whether
// the fence refuses application writes. It is a read and nothing more: it
// takes no lock, so it decides nothing a write may rest on, and its
// qualified catalog reads do not depend on db's search_path (CO-9).
func WriteFencePresent(ctx context.Context, db dbconn.RowQuerier, schema, table string) (bool, error) {
	var present bool
	if err := db.QueryRow(ctx, writeFencePresentSQL, schema, table, WriteFenceTrigger).Scan(&present); err != nil {
		return false, fmt.Errorf("read write fence on %s.%s: %w", schema, table, err)
	}
	return present, nil
}

// publicationPresentSQL reports whether a publication bears the name.
// Every catalog name is qualified (CO-9).
const publicationPresentSQL = `
SELECT EXISTS (
	SELECT 1
	FROM pg_catalog.pg_publication p
	WHERE p.pubname OPERATOR(pg_catalog.=) $1
)`

// findLeftovers reads what stands under the table's derived names, in one
// bounded read-only transaction that confirms the table lock (LK-1), and
// then the slot, which only a slot of the engine's in this database counts
// as: a slot of the name another database owns is not this table's run's.
// Under the lock no run on the table can make or drop any of them, so the
// reading holds until the discard acts on it.
func (r *Runner) findLeftovers(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, shape preflight.CopySwapShape) (leftovers, error) {
	found, err := r.findRelationLeftovers(ctx, pool, lock, shape)
	if err != nil {
		return leftovers{}, err
	}
	return readLeftoverSlot(ctx, pool, shape.DecodingName(), found)
}

// readLeftoverSlot adds to found the slot of the derived name, which only
// a slot of the engine's in this database counts as.
func readLeftoverSlot(ctx context.Context, pool *pgxpool.Pool, name string, found leftovers) (leftovers, error) {
	status, slotFound, err := decode.InspectSlot(ctx, pool, name)
	if err != nil {
		return leftovers{}, fmt.Errorf("inspect slot %s: %w", name, err)
	}
	found.slot = slotFound && status.Own
	found.held = found.slot && status.Active
	found.holder = status.ActivePID
	return found, nil
}

// findRelationLeftovers reads the shadow, the fence, and the publication.
func (r *Runner) findRelationLeftovers(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, shape preflight.CopySwapShape) (leftovers, error) {
	schema, table := shape.Schema(), shape.Table()
	ctx, stop := lock.Bind(ctx)
	defer stop()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return leftovers{}, fmt.Errorf("begin leftover read for %s.%s: %w", schema, table, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if err := setBudgets(ctx, tx, r.opts.Shadow); err != nil {
		return leftovers{}, err
	}
	if err := pinCatalogSearchPath(ctx, tx); err != nil {
		return leftovers{}, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return leftovers{}, lockLossCause(lock, err)
	}
	sourceOID, sourceFound, err := lookupRelation(ctx, tx, schema, table)
	if err != nil {
		return leftovers{}, err
	}
	if err := requireProvenSource(shape, sourceOID, sourceFound); err != nil {
		return leftovers{}, err
	}
	var found leftovers
	if _, found.shadow, err = lookupRelation(ctx, tx, schema, ShadowName(schema, table)); err != nil {
		return leftovers{}, err
	}
	if found.fence, err = WriteFencePresent(ctx, tx, schema, table); err != nil {
		return leftovers{}, err
	}
	if err := tx.QueryRow(ctx, publicationPresentSQL, shape.DecodingName()).Scan(&found.publication); err != nil {
		return leftovers{}, fmt.Errorf("read publication %s: %w", shape.DecodingName(), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return leftovers{}, fmt.Errorf("commit leftover read for %s.%s: %w", schema, table, err)
	}
	return found, nil
}

// requireProvenSource refuses, before anything is dropped, a discard
// whose shape no longer describes the relation under the table's name:
// the table was dropped after the proof, which wraps
// preflight.ErrTableNotFound and is discarded under a GoneTable instead,
// or it was replaced by another relation, whose shape is proven afresh.
// Both refusals wrap errShapeOutdated, which DiscardByName keys its one
// retry on, apart from the cutover-relation-replaced refusals of a swap's
// own checks, which a second proof cannot change.
func requireProvenSource(shape preflight.CopySwapShape, oid uint32, found bool) error {
	schema, table := shape.Schema(), shape.Table()
	if !found {
		// INV: ST-6 — a shape proof describes a table that stands; the
		// shadow and hold of a table since dropped are DiscardGone's.
		return refuse(CauseRelationReplaced, []error{errShapeOutdated, preflight.ErrTableNotFound}, "%s.%s no longer exists: it was dropped after its shape was proven, so discard it as a table since dropped", schema, table)
	}
	if oid != shape.OID() {
		// INV: ST-6 — the proof is the relation's, by OID, not the name's.
		return refuse(CauseRelationReplaced, []error{errShapeOutdated}, "%s.%s is relation %d, its shape was proven on relation %d; prove its shape again", schema, table, oid, shape.OID())
	}
	return nil
}

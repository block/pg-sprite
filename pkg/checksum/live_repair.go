package checksum

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
)

// repairLive recopies every confirmed divergence in one transaction with
// the catch-up's flushes held, resumes them, waits for the catch-up to
// confirm past the recopy, and settles each
// repaired chunk again, in key order, stopping at the first that does not
// settle clean. The repairs it returns are the ones that committed: none
// when the recopy failed, all of them with any error the settling raises.
func (v *Verifier) repairLive(ctx context.Context, pool *pgxpool.Pool, mismatches []Mismatch, live LiveOptions) ([]Repair, error) {
	stmts, err := v.digestStatements(ctx, pool)
	if err != nil {
		return nil, err
	}
	repairs, recopied, err := v.recopyFenced(ctx, pool, mismatches, live.Flushes)
	if err != nil {
		return nil, err
	}
	for _, repair := range repairs {
		if err := v.settleRepair(ctx, pool, stmts, repair, recopied, live); err != nil {
			return repairs, err
		}
	}
	return repairs, nil
}

// recopyFenced is the recopy for a shadow the stream is writing: the same
// delete-every-chunk-then-copy-every-chunk transaction, with the stream's
// flushes held off the shadow while it runs. The hold is the catch-up's
// own: flushes.Pause returns once no flush is in flight and none starts
// until the resume, while the catch-up goes on reading and confirming the
// stream, so a recopy of any length neither waits behind a flush nor
// holds one past its lock_timeout. The flushes are resumed once the recopy
// has committed, before the catch-up is waited on, since confirming past
// the recopy needs them; the flushes that then land replay images the
// recopy has already put back, or changes that committed after it, and
// the shadow converges on the source as it does after any copy. SHARE
// MODE on the shadow is kept under the hold as the guarantee against every
// other writer: it conflicts with the ROW EXCLUSIVE a write holds, so
// nothing interleaves with the delete and the copy, and the wait for it is
// bounded by the transaction's lock_timeout. The marker is written after
// the copy and before the commit: every source change the copy saw
// committed before it, so once the catch-up confirms past it the shadow
// holds the recopy and everything since.
func (v *Verifier) recopyFenced(ctx context.Context, pool *pgxpool.Pool, mismatches []Mismatch, flushes FlushGate) ([]Repair, decode.LSN, error) {
	resume, err := flushes.Pause(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("hold the catch-up's flushes off shadow %s.%s for repair: %w", v.shadow.Schema(), v.shadow.ShadowTable(), err)
	}
	defer resume()
	tx, err := v.begin(ctx, pool, repairWrite())
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	// INV: LK-2
	if _, err := tx.Exec(ctx, v.fenceSQL); err != nil {
		return nil, 0, fmt.Errorf("fence every other writer out of shadow %s.%s for repair: %w", v.shadow.Schema(), v.shadow.ShadowTable(), err)
	}
	repairs, err := v.recopyIn(ctx, tx, mismatches)
	if err != nil {
		return nil, 0, err
	}
	recopied, err := v.markPosition(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit repair of %d chunks of %s.%s: %w", len(repairs), v.target.Schema(), v.target.Table(), err)
	}
	v.countRepaired(len(repairs))
	return repairs, recopied, nil
}

// settleRepair reads a repaired chunk once the catch-up has confirmed past
// the recopy and, when the two sides still differ, settles it key by key
// as the sweep settles a differing chunk. A chunk that settles clean is
// repaired; one with a key confirmed divergent after its repair is a
// RepairError (CO-2), and one that cannot be settled is an UnresolvedError.
func (v *Verifier) settleRepair(ctx context.Context, pool *pgxpool.Pool, stmts statements, repair Repair, recopied decode.LSN, live LiveOptions) error {
	chunk := repair.Mismatch.Chunk
	// The recopy left no rows to compare the first reread with, so the
	// wait is for the recopy's own position and the first reread stands on
	// its own: equal is repaired, anything else is settled from there, with
	// that reread counted among the chunk's attempts.
	prior := observation{chunk: chunk, lsn: recopied}
	if err := v.awaitConfirmed(ctx, prior, 0, live); err != nil {
		return err
	}
	now, err := v.observe(ctx, pool, stmts, chunk)
	if err != nil {
		return err
	}
	v.countReread()
	v.countSettleRows(now)
	const rereads = 1
	if source, shadow := now.digests(); source == shadow {
		return nil
	}
	settled, err := v.settle(ctx, pool, stmts, now, rereads, live)
	if err != nil {
		return err
	}
	if settled.diverged > 0 {
		// INV: CO-2
		return &RepairError{Repair: repair, After: settled.last.mismatch()}
	}
	return nil
}

// fenceSQL is the one statement a live repair runs before its deletes: a
// SHARE MODE lock on the shadow, which conflicts with the ROW EXCLUSIVE
// any writer holds while it writes — a flush the gate did not hold, or a
// writer that is not the stream's — and blocks none of the ACCESS SHARE
// readers.
func fenceSQL(shadow copier.Shadow) string {
	return "LOCK TABLE " + pgx.Identifier{shadow.Schema(), shadow.ShadowTable()}.Sanitize() + " IN SHARE MODE"
}

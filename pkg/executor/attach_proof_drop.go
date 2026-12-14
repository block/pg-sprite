package executor

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
)

// dropAttachProof takes the proof's CHECK off its table, whether NOT VALID
// or validated: the inverse of ensureAttachProof. It is idempotent: with
// nothing under the proof's name it drops nothing. A name held by a
// constraint that is not a CHECK is refused, and the constraint left as it
// was. Like the ADD, the DROP waits outside the lock queue, up to
// holderWait, then proves the table and decides again under its lock in one
// brief transaction, so a CHECK the name no longer resolves to is never
// dropped.
func dropAttachProof(ctx context.Context, pool *pgxpool.Pool, proof attachProof, holderWait time.Duration, tracker *progress.Tracker) error {
	if err := proof.validate(); err != nil {
		return err
	}
	// INV: LK-2 — the DROP takes ACCESS EXCLUSIVE, so it requests its lock
	// once no long-lived reader or writer holds the table, or once
	// holderWait runs out. As for the ADD, a holder that outlasts the wait
	// does not end the step: the DROP still requests its lock under its
	// lock budget, so the outcome is not read.
	if _, err := waitOutsideLockQueue(ctx, pool, proof.lockedTables(), holderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return err
	}
	tx := briefTx{pool: pool}
	err := tx.run(ctx, "drop the attach proof of "+proof.qualified(), catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			// INV: ST-7 — the table stays under its name, and its
			// constraints stay as read, until the transaction ends.
			if err := lockAndProveAttachProofTable(ctx, tx, proof); err != nil {
				return err
			}
			state, _, err := readAttachProof(ctx, tx, proof)
			if err != nil {
				return err
			}
			if state == attachProofAddNeeded {
				return nil
			}
			// INV: LK-2 — dropping a CHECK changes only the catalog, under
			// the pool's lock_timeout and statement_timeout.
			_, err = tx.Exec(ctx, proof.dropSQL())
			return err
		})
	if err != nil {
		return fmt.Errorf("drop attach proof %s on %s: %w", proof.name(), proof.qualified(), err)
	}
	return nil
}

// otherBoundProofsSQL lists the bound proof CHECKs on a table, by the name
// prefix every bound proof carries, other than the one named, in name
// order, each with whether it is validated. Every relation and function is
// pg_catalog-qualified (CO-9).
const otherBoundProofsSQL = `SELECT conname::pg_catalog.text, convalidated
	FROM pg_catalog.pg_constraint
	WHERE conrelid OPERATOR(pg_catalog.=) $1
	  AND contype OPERATOR(pg_catalog.=) 'c'
	  AND pg_catalog.starts_with(conname::pg_catalog.text, $2)
	  AND conname OPERATOR(pg_catalog.<>) $3
	ORDER BY 1`

// staleBoundProof is a bound proof CHECK on a table under a name other than
// the one the current attach derives.
type staleBoundProof struct {
	name      string
	validated bool
}

// boundProofPrefix is the name prefix every bound proof carries.
const boundProofPrefix = attachProofNamePrefix + string(attachProofBound) + "_"

// dropOtherBoundProofs drops the bound proof CHECKs on the proof's table
// other than proof that pick takes, and returns their names. A proof is
// rendered from the bound, and a DEFAULT partition's from the parent's
// other partitions, so an earlier attach of the table under another bound,
// or one that stopped before the partitions changed, leaves a proof of
// another expression under another name. It would refuse rows the table
// now takes and stay after the attach. The names carry the reserved prefix,
// so the step drops only CHECKs an attach added. Like dropAttachProof, it
// waits outside the lock queue, then reads the names again under the
// table's lock and drops them in one brief transaction.
func dropOtherBoundProofs(ctx context.Context, pool *pgxpool.Pool, proof attachProof, holderWait time.Duration, tracker *progress.Tracker,
	pick func(name string) bool) ([]string, error) {
	var names []string
	err := briefTx{pool: pool}.read(ctx, "read the bound proofs of "+proof.qualified(), func(ctx context.Context, q querier) error {
		var err error
		names, err = pickedBoundProofs(ctx, q, proof, pick)
		return err
	})
	if err != nil || len(names) == 0 {
		return nil, err
	}
	if _, err := waitOutsideLockQueue(ctx, pool, proof.lockedTables(), holderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return nil, err
	}
	err = briefTx{pool: pool}.run(ctx, "drop the stale bound proofs of "+proof.qualified(), catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := lockAndProveAttachProofTable(ctx, tx, proof); err != nil {
				return err
			}
			var err error
			if names, err = pickedBoundProofs(ctx, tx, proof, pick); err != nil {
				return err
			}
			for _, name := range names {
				// INV: LK-2 — dropping a CHECK changes only the catalog,
				// under the pool's lock_timeout and statement_timeout.
				if _, err := tx.Exec(ctx, "ALTER TABLE "+pgx.Identifier{proof.schema, proof.table}.Sanitize()+
					" DROP CONSTRAINT "+pgx.Identifier{name}.Sanitize()); err != nil {
					return fmt.Errorf("drop stale bound proof %s on %s: %w", name, proof.qualified(), err)
				}
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// readOtherBoundProofs reads the bound proof CHECKs on the proof's table
// other than proof.
func readOtherBoundProofs(ctx context.Context, q querier, proof attachProof) ([]staleBoundProof, error) {
	rows, err := q.Query(ctx, otherBoundProofsSQL, proof.tableOID, boundProofPrefix, proof.name())
	if err != nil {
		return nil, fmt.Errorf("read the bound proofs of %s: %w", proof.qualified(), err)
	}
	stale, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (staleBoundProof, error) {
		var s staleBoundProof
		err := r.Scan(&s.name, &s.validated)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the bound proofs of %s: %w", proof.qualified(), err)
	}
	return stale, nil
}

// pickedBoundProofs is the names of the other bound proofs that pick takes.
func pickedBoundProofs(ctx context.Context, q querier, proof attachProof, pick func(name string) bool) ([]string, error) {
	stale, err := readOtherBoundProofs(ctx, q, proof)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, s := range stale {
		if pick(s.name) {
			names = append(names, s.name)
		}
	}
	return names, nil
}

// everyBoundProof takes every other bound proof.
func everyBoundProof(string) bool { return true }

func (p attachProof) dropSQL() string {
	return "ALTER TABLE " + pgx.Identifier{p.schema, p.table}.Sanitize() +
		" DROP CONSTRAINT " + pgx.Identifier{p.name()}.Sanitize()
}

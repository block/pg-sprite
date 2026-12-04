package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/progress"
)

// The sub-partitioned partition's step of the partitioned foreign key build.
// A partitioned table's ADD FOREIGN KEY adopts the validated foreign key of
// the same definition on each partition directly under it, and a
// sub-partitioned partition's foreign key is one it can adopt. So the build
// gives the foreign key from the bottom of the tree up: every leaf first,
// then every sub-partitioned partition, deepest first, whose ADD FOREIGN KEY
// adopts its own partitions' foreign keys the way the parent's does, then the
// parent. A sub-partitioned partition's foreign key takes the name a leaf's
// would, derived from the requested name and the partition's OID.

// addSubPartitionFK runs a sub-partitioned partition's step and reports
// whether it added the partition's foreign key. Its ADD FOREIGN KEY takes
// SHARE ROW EXCLUSIVE on the partition, every partition under it, and the
// referenced table, and ACCESS EXCLUSIVE on the referenced table while it
// drops each adopted foreign key's own triggers there, and holds them until
// the transaction ends; it validates nothing. The step proves first, under
// those locks, that every partition directly under it has the validated
// foreign key its step recorded. A partition that appeared since the pass
// listed the tree has none, so the step adds nothing and the next pass
// covers it.
func (f *partitionedFKFlow) addSubPartitionFK(ctx context.Context, n partitionNode) (bool, error) {
	fk := f.fk
	fk.spec.name = derivedPartitionIndexName(f.fk.spec.name, n.oid)
	target := indexTarget{tableOID: n.oid, schema: n.schema, table: n.name}
	f.startStep(progress.OperationBrief, parentFKSQL(target, fk.spec))
	var out parentFKOutcome
	err := f.tx.run(ctx, "add the foreign key of partition "+n.qualified(), catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			// The lock of the partitions under it can deadlock as the ADD
			// can, so both are typed as this build's deadlock.
			err := lockFKSubPartition(ctx, tx, n)
			if err == nil {
				out, err = adoptPartitionFKs(ctx, tx, target, fk, f.leaves)
			}
			return deadlockedFK(err, fk.spec.name, n.qualified())
		})
	if err != nil {
		return false, err
	}
	if !out.added {
		return false, nil
	}
	return true, f.record(n, leafFKResult{action: leafFKAdopted, constraint: fk.spec.name, constraintOID: out.constraintOID})
}

// lockFKSubPartition locks the sub-partitioned partition and every partition
// under it SHARE ROW EXCLUSIVE, the lock its ADD FOREIGN KEY takes, and
// proves it is still the partition the pass listed, under its name and
// directly under the same table. A detach of the partition needs a lock this
// one excludes, so the proof holds until the transaction ends.
// INV: LK-2 — the lock is taken before anything is proved, its wait bounded
// by the transaction's lock_timeout.
// INV: ST-7 — the statement names the partition and the server resolves the
// name, so the name must still be the partition the pass listed.
func lockFKSubPartition(ctx context.Context, tx pgx.Tx, n partitionNode) error {
	if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{n.schema, n.name}.Sanitize()+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateUndefinedTable {
			return fmt.Errorf("%w: ST-7: partition %s no longer exists under that name; it was renamed or dropped since the build listed it",
				ErrInvariantViolation, n.qualified())
		}
		return err
	}
	return proveNodeIn(ctx, tx, n)
}

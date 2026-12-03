package executor

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AdmitAttachPartition is the catalog half of the online attach's admission,
// for a statement [AdmitAttachPartitionShape] admits, read from the live
// catalog on pool without the attach's lock. It makes the attach's own
// checks, in the attach's order, up to the first step that would give the
// table anything: the parent, the table, and the parent's DEFAULT partition
// resolve as the attach resolves them (ErrNotPartitionedTable,
// ErrAttachPartitionTable), the bound must be one the attach can prove
// (CodeAttachPartitionBoundUnprovable), a table to prepare must be a child of
// nothing (ErrAttachPartitionTable), and a DEFAULT partition needs
// acceptDefaultWindow (ErrAttachPartitionDefaultWindow). A table already
// attached to the parent under the statement's bound is admitted, as the
// attach only drops the proofs an earlier run left on it; under another
// bound it is refused as the attach refuses it
// (CodeAttachPartitionUnderAnotherBound). What the attach decides while it prepares the
// table, such as the parent's CHECKs and indexes it must match, is not part
// of it, so a caller does not claim it.
func AdmitAttachPartition(ctx context.Context, pool *pgxpool.Pool, sql string, acceptDefaultWindow bool) error {
	attach, err := admitAttachPartitionShape(sql)
	if err != nil {
		return err
	}
	f := attachPartitionFlow{
		pool:       pool,
		attach:     attach,
		searchPath: AttemptSearchPath(attach.ParentSchema, nil),
		opts:       AttachPartitionOptions{AcceptDefaultWriteWindow: acceptDefaultWindow},
	}
	table, target, err := f.resolveTarget(ctx)
	if err != nil {
		return err
	}
	m, err := f.readMembership(ctx, table, target)
	if err != nil {
		return err
	}
	if m.isPartitionOf(target.parentOID) {
		return f.requireAttachedUnderStatement(ctx, table, target, m)
	}
	return f.refusePrepare(m, table, target)
}

// requireAttachedUnderStatement compares the bound a table already attached
// to the parent carries with the statement's, the comparison the attach step
// makes before it drops leftover proofs.
func (f attachPartitionFlow) requireAttachedUnderStatement(ctx context.Context, table attachTable, target attachPartitionTarget, m attachMembership) error {
	return briefTx{pool: f.pool}.read(ctx, "compare the bound of "+table.qualified(), func(ctx context.Context, q querier) error {
		key, err := readAttachKey(ctx, q, target.parentOID)
		if err != nil {
			return err
		}
		reviewed, err := resolveAttachBound(ctx, q, key, f.attach.Bound)
		if err != nil {
			return err
		}
		return requireAttachedUnder(ctx, q, key, reviewed, target.bound, m.bound)
	})
}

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
// nothing and, when plain, have no inheritance children
// (ErrAttachPartitionTable), every unique index and key of the
// parent must contain the partition key of a partitioned one and of every
// sub-partitioned partition below it (*UniqueIndexPartitionKeyError), a
// column the parent declares NOT NULL may be neither a nullable column of a
// composite type (CodeAttachPartitionColumnRowType) nor, on PostgreSQL 18,
// one with a NOT VALID not-null constraint
// (CodeAttachPartitionNotNullNotValid), the parent may have no EXCLUDE
// constraint, and no DEFERRABLE key or key whose index is not the plain
// unique btree index on its columns, that the table does not already have
// (CodeAttachPartitionIndexUnsupported), and a DEFAULT partition needs
// acceptDefaultWindow
// (ErrAttachPartitionDefaultWindow). A table already
// attached to the parent under the statement's bound is admitted, as the
// attach only drops the proofs an earlier run left on it; under another
// bound it is refused as the attach refuses it
// (CodeAttachPartitionUnderAnotherBound). What the attach decides while it
// gives the table what it needs, such as the parent's CHECKs it must match
// and the indexes it builds, is not part of it, so a caller does not claim
// it. opensWindow reports that
// the admitted attach will open the DEFAULT partition's write window, which
// only an accepted window admits; it is false for a parent with no DEFAULT
// partition and for a table already attached, which the attach does not
// prepare.
func AdmitAttachPartition(ctx context.Context, pool *pgxpool.Pool, sql string, acceptDefaultWindow bool) (opensWindow bool, err error) {
	attach, err := admitAttachPartitionShape(sql)
	if err != nil {
		return false, err
	}
	f := attachPartitionFlow{
		pool:       pool,
		attach:     attach,
		searchPath: AttemptSearchPath(attach.ParentSchema, nil),
		opts:       AttachPartitionOptions{AcceptDefaultWriteWindow: acceptDefaultWindow},
	}
	table, attached, target, err := f.resolveTarget(ctx)
	if err != nil {
		return false, err
	}
	if attached.found {
		return false, nil
	}
	m, err := f.readMembership(ctx, table, target)
	if err != nil {
		return false, err
	}
	if m.isPartitionOf(target.parentOID) {
		return false, f.requireAttachedUnderStatement(ctx, table, target, m)
	}
	if err := f.refusePrepare(ctx, m, table, target); err != nil {
		return false, err
	}
	return target.hasDefault(), nil
}

// requireAttachedUnderStatement compares the bound a table already attached
// to the parent carries with the statement's, the comparison the attach step
// makes before it drops leftover proofs.
func (f attachPartitionFlow) requireAttachedUnderStatement(ctx context.Context, table attachTable, target attachPartitionTarget, m attachMembership) error {
	return briefTx{pool: f.pool}.read(ctx, "compare the bound of "+table.qualified(), func(ctx context.Context, q querier) error {
		return requireAttachedUnderBound(ctx, q, target.parentOID, f.attach.Bound, target.bound, m.bound)
	})
}

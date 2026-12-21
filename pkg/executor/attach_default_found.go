package executor

import (
	"context"
)

// A rerun of the attach, or of the online create, of a DEFAULT partition
// that is already attached. A DEFAULT bound's proof is rendered from the
// parent's other partitions, and a partition whose detach has not finished
// refuses the rendering, so the flow finds a table already attached before
// it derives any proof: the table needs none. Its bound is still compared
// with the statement's, and every bound proof left on it is dropped.

// attachedDefault is a DEFAULT bound's table found already a partition of
// the parent.
type attachedDefault struct {
	found bool
	// bound is the partition's bound as the server prints it.
	bound string
}

// findAttachedDefault reports, for a DEFAULT bound, whether the table is
// already a partition of the parent, and when it is, requires it to be
// attached under the statement's bound: one attached under a range, list,
// or hash bound is refused (CodeAttachPartitionUnderAnotherBound). For a
// FOR VALUES bound it reads nothing and finds nothing; the attach step finds
// such a table with the proofs it derives.
func (f attachPartitionFlow) findAttachedDefault(ctx context.Context, parentOID uint32, table attachTable) (attachedDefault, error) {
	if !f.attach.Bound.Default {
		return attachedDefault{}, nil
	}
	// The table's proof names the table only: no expression is derived for
	// a table already attached.
	self := table.proof(attachProofBound, "", "")
	var attached attachedDefault
	err := briefTx{pool: f.pool}.read(ctx, "read the parents of "+table.qualified(), func(ctx context.Context, q querier) error {
		attached = attachedDefault{}
		m, err := readAttachMembership(ctx, q, self)
		if err != nil {
			return err
		}
		if !m.isPartitionOf(parentOID) {
			return nil
		}
		if err := requireAttachedUnderBound(ctx, q, parentOID, f.attach.Bound, self, m.bound); err != nil {
			return err
		}
		attached = attachedDefault{found: true, bound: m.bound}
		return nil
	})
	if err != nil {
		return attachedDefault{}, err
	}
	return attached, nil
}

// keepAttachedDefault drops every bound proof on the table found attached
// and reports it found. An attached table keeps no bound proof, so every
// CHECK under the reserved prefix is a leftover, whichever partitions it
// was rendered from. The proof passed to dropOtherBoundProofs carries no
// expression, so the name it excludes is one no proof ever carries.
func (f attachPartitionFlow) keepAttachedDefault(ctx context.Context, table attachTable, bound string) error {
	dropped, err := dropOtherBoundProofs(ctx, f.pool, table.proof(attachProofBound, "", ""), f.opts.HolderWait, f.tracker, everyBoundProof)
	for _, name := range dropped {
		f.record(AttachPartitionStepBoundProof, name, attachPartitionStepDropped)
	}
	if err != nil {
		return err
	}
	f.rep.Bound, f.rep.Attached = bound, false
	return nil
}

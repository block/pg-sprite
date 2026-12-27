package copier

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/internal/chunksql"
)

// confirmPartitionPair refuses a write for a partition tree's copy unless,
// read in the write's own transaction after the root and both relations
// are locked and the two proven by OID, the root's proven name still names
// the proven root, the source is still a leaf partition of the proven tree,
// the shadow a leaf partition of another tree, and the two leaves bounded
// alike at every level up to their roots. A source detached from the tree,
// or one that is itself partitioned, is not the relation the copy was
// proven for: its rows are no longer the tree's, or are another level's. A
// shadow that is a partition of the source tree would put the copy's
// writes, and the resume clear's deletes, into live rows; no shadow build
// makes one, so the caller paired it. A shadow leaf bounded otherwise than
// its source is another leaf's counterpart, whose rows the resume clear
// would delete before any insert could fail on its bound. A root renamed
// since the proof leaves its leaves where they were, but the table lock is
// keyed on the root's name, so a run under the new name would hold a lock
// of its own over the same leaves (LK-1).
func (c *Copier) confirmPartitionPair(ctx context.Context, tx pgx.Tx) error {
	// INV: ST-6, LK-1
	p, err := chunksql.PartitionPair(ctx, tx, chunksql.Pair{
		Root: c.target.OID(), Schema: c.target.Schema(), Table: c.target.Table(),
		Source: c.shadow.SourceOID(), Shadow: c.shadow.ShadowOID(),
	})
	if err != nil {
		return fmt.Errorf("read the partition pair %s and %s of %s.%s: %w", c.shadow.SourceTable(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table(), err)
	}
	if !p.RootNamed {
		return refuse(CauseRelationReplaced, nil, "%s.%s is no longer the root the proof was minted for, relation %d",
			c.target.Schema(), c.target.Table(), c.target.OID())
	}
	if !p.SourceLeaf {
		return refuse(CauseRelationReplaced, nil, "source %s.%s is not a leaf partition of the tree rooted at %s.%s",
			c.shadow.Schema(), c.shadow.SourceTable(), c.target.Schema(), c.target.Table())
	}
	if p.ShadowInSourceTree {
		return refuse(CauseShadowMismatch, nil, "shadow %s.%s is a partition of the tree rooted at %s.%s, which it copies",
			c.shadow.Schema(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table())
	}
	if !p.ShadowLeaf {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is not a leaf partition of another tree",
			c.shadow.Schema(), c.shadow.ShadowTable())
	}
	if !p.SameBounds {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is not bounded as source %s.%s is at every level of its tree",
			c.shadow.Schema(), c.shadow.ShadowTable(), c.shadow.Schema(), c.shadow.SourceTable())
	}
	return nil
}

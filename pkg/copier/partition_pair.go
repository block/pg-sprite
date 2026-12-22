package copier

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/internal/chunksql"
)

// confirmPartitionPair refuses a write for a partition tree's copy unless,
// read in the write's own transaction after both relations are locked and
// proven by OID, the source is still a leaf partition of the proven tree
// and the shadow a leaf partition of another tree. A source detached from
// the tree, or one that is itself partitioned, is not the relation the
// copy was proven for: its rows are no longer the tree's, or are another
// level's. A shadow that is a partition of the source tree would put the
// copy's writes, and the resume clear's deletes, into live rows. The
// shadow's being a leaf of its own tree is what lets a row the shadow
// partition's bound does not admit fail the insert, since the server
// checks a partition's constraint on a direct insert into it.
func (c *Copier) confirmPartitionPair(ctx context.Context, tx pgx.Tx) error {
	// INV: ST-6
	sourceInTree, shadowLeaf, err := chunksql.PartitionPair(ctx, tx, c.target.OID(), c.shadow.SourceOID(), c.shadow.ShadowOID())
	if err != nil {
		return fmt.Errorf("read the partition pair %s and %s of %s.%s: %w", c.shadow.SourceTable(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table(), err)
	}
	if !sourceInTree {
		return refuse(CauseRelationReplaced, nil, "source %s.%s is not a leaf partition of the tree rooted at %s.%s",
			c.shadow.Schema(), c.shadow.SourceTable(), c.target.Schema(), c.target.Table())
	}
	if !shadowLeaf {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is not a leaf partition outside the tree rooted at %s.%s",
			c.shadow.Schema(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table())
	}
	return nil
}

package copier

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// partitionPair is what partitionPairSQL reads of a tree copy's pair; each
// answer is NULL when its relation no longer exists.
type partitionPair struct {
	rootNamed, sourceLeaf, shadowInSourceTree, shadowLeaf, sameBounds *bool
}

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
	var p partitionPair
	err := tx.QueryRow(ctx, partitionPairSQL, c.target.OID(), c.shadow.SourceOID(), c.shadow.ShadowOID(), c.target.Schema(), c.target.Table()).
		Scan(&p.rootNamed, &p.sourceLeaf, &p.shadowInSourceTree, &p.shadowLeaf, &p.sameBounds)
	if err != nil {
		return fmt.Errorf("read the partition pair %s and %s of %s.%s: %w", c.shadow.SourceTable(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table(), err)
	}
	if !isTrue(p.rootNamed) {
		return refuse(CauseRelationReplaced, nil, "%s.%s is no longer the root the proof was minted for, relation %d",
			c.target.Schema(), c.target.Table(), c.target.OID())
	}
	if !isTrue(p.sourceLeaf) {
		return refuse(CauseRelationReplaced, nil, "source %s.%s is not a leaf partition of the tree rooted at %s.%s",
			c.shadow.Schema(), c.shadow.SourceTable(), c.target.Schema(), c.target.Table())
	}
	if isTrue(p.shadowInSourceTree) {
		return refuse(CauseShadowMismatch, nil, "shadow %s.%s is a partition of the tree rooted at %s.%s, which it copies",
			c.shadow.Schema(), c.shadow.ShadowTable(), c.target.Schema(), c.target.Table())
	}
	if !isTrue(p.shadowLeaf) {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is not a leaf partition of another tree",
			c.shadow.Schema(), c.shadow.ShadowTable())
	}
	if !isTrue(p.sameBounds) {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is not bounded as source %s.%s is at every level of its tree",
			c.shadow.Schema(), c.shadow.ShadowTable(), c.shadow.Schema(), c.shadow.SourceTable())
	}
	return nil
}

// isTrue reads a catalog answer that is NULL for a relation that is gone.
func isTrue(b *bool) bool { return b != nil && *b }

// partitionPairSQL answers, for the tree root $1, whether $4.$5 still names
// it, whether relation $2 is a leaf partition under it, whether relation $3
// is a partition under it,
// whether $3 is a leaf partition at all, and whether the two carry the same
// partition bounds from the leaf up to the root, level by level. Every
// catalog name and operator is qualified, as the session's pinned path
// already makes them resolve (CO-9).
const partitionPairSQL = `
	WITH bounds(relid, chain) AS (
		SELECT r.relid,
		       (SELECT pg_catalog.array_agg(pg_catalog.pg_get_expr(c.relpartbound, c.oid) ORDER BY a.ord)
		          FROM pg_catalog.pg_partition_ancestors(r.relid::pg_catalog.regclass) WITH ORDINALITY AS a(relid, ord)
		          JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) a.relid)
		  FROM (VALUES ($2::pg_catalog.oid), ($3::pg_catalog.oid)) AS r(relid)
	)
	SELECT
		COALESCE((SELECT r.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		   FROM pg_catalog.pg_class r
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) r.relnamespace
		  WHERE n.nspname OPERATOR(pg_catalog.=) $4 AND r.relname OPERATOR(pg_catalog.=) $5), false),
		(SELECT s.relkind OPERATOR(pg_catalog.=) 'r' AND s.relispartition
		        AND pg_catalog.pg_partition_root(s.oid::pg_catalog.regclass)::pg_catalog.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		   FROM pg_catalog.pg_class s
		  WHERE s.oid OPERATOR(pg_catalog.=) $2::pg_catalog.oid),
		(SELECT h.relispartition
		        AND pg_catalog.pg_partition_root(h.oid::pg_catalog.regclass)::pg_catalog.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		   FROM pg_catalog.pg_class h
		  WHERE h.oid OPERATOR(pg_catalog.=) $3::pg_catalog.oid),
		(SELECT h.relkind OPERATOR(pg_catalog.=) 'r' AND h.relispartition
		   FROM pg_catalog.pg_class h
		  WHERE h.oid OPERATOR(pg_catalog.=) $3::pg_catalog.oid),
		(SELECT s.chain OPERATOR(pg_catalog.=) h.chain
		   FROM bounds s, bounds h
		  WHERE s.relid OPERATOR(pg_catalog.=) $2::pg_catalog.oid
		    AND h.relid OPERATOR(pg_catalog.=) $3::pg_catalog.oid)`

package chunksql

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// rowQuerier runs one single-row query in the transaction whose catalog view
// the read should see.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// PartitionPair reads, on q, whether relation source is still a leaf
// partition under the partition tree rooted at root, and whether relation
// shadow is a leaf partition under another root. A relation that no longer
// exists reads false. The copier's chunk and the verifier's read and repair
// of a tree's partition pair both confirm it after locking the two
// relations and proving them by OID; the caller decides the refusal shape —
// a copier cause or the verifier's invariant violation.
func PartitionPair(ctx context.Context, q rowQuerier, root, source, shadow uint32) (sourceInTree, shadowLeaf bool, err error) {
	var inTree, leaf *bool
	if err := q.QueryRow(ctx, partitionPairSQL, root, source, shadow).Scan(&inTree, &leaf); err != nil {
		return false, false, err
	}
	return inTree != nil && *inTree, leaf != nil && *leaf, nil
}

// partitionPairSQL answers, for the tree root $1, whether relation $2 is a
// leaf partition under it and whether relation $3 is a leaf partition under
// another root; a relation that no longer exists answers NULL. Every
// catalog name and operator is qualified, as the session's pinned path
// already makes them resolve (CO-9).
const partitionPairSQL = `
	SELECT
		(SELECT s.relkind OPERATOR(pg_catalog.=) 'r' AND s.relispartition
		        AND pg_catalog.pg_partition_root(s.oid::pg_catalog.regclass)::pg_catalog.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		   FROM pg_catalog.pg_class s
		  WHERE s.oid OPERATOR(pg_catalog.=) $2::pg_catalog.oid),
		(SELECT h.relkind OPERATOR(pg_catalog.=) 'r' AND h.relispartition
		        AND pg_catalog.pg_partition_root(h.oid::pg_catalog.regclass)::pg_catalog.oid OPERATOR(pg_catalog.<>) $1::pg_catalog.oid
		   FROM pg_catalog.pg_class h
		  WHERE h.oid OPERATOR(pg_catalog.=) $3::pg_catalog.oid)`

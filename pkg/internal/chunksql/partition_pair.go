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

// Pair names a partition tree's copy pair to read: the proven root by OID
// and by the schema and name it was proven under, and the source leaf and
// its shadow leaf by OID.
type Pair struct {
	Root           uint32
	Schema, Table  string
	Source, Shadow uint32
}

// PairFacts is what the catalog says of a Pair. A relation that no longer
// exists reads false for every answer about it.
type PairFacts struct {
	// RootNamed: Schema.Table still names Root.
	RootNamed bool
	// SourceLeaf: Source is a leaf partition under Root.
	SourceLeaf bool
	// ShadowInSourceTree: Shadow is a partition under Root.
	ShadowInSourceTree bool
	// ShadowLeaf: Shadow is a leaf partition of some tree.
	ShadowLeaf bool
	// SameBounds: Source and Shadow carry the same partition bounds from
	// the leaf up to their roots, level by level.
	SameBounds bool
}

// PartitionPair reads, on q, the catalog facts of p. The copier's chunk and
// the verifier's read and repair of a tree's partition pair both confirm
// them after locking the root and the two relations and proving the two by
// OID; the caller decides the refusal shape, a copier cause or the
// verifier's invariant violation.
func PartitionPair(ctx context.Context, q rowQuerier, p Pair) (PairFacts, error) {
	var rootNamed, sourceLeaf, shadowInSourceTree, shadowLeaf, sameBounds *bool
	err := q.QueryRow(ctx, partitionPairSQL, p.Root, p.Source, p.Shadow, p.Schema, p.Table).
		Scan(&rootNamed, &sourceLeaf, &shadowInSourceTree, &shadowLeaf, &sameBounds)
	if err != nil {
		return PairFacts{}, err
	}
	return PairFacts{
		RootNamed:          isTrue(rootNamed),
		SourceLeaf:         isTrue(sourceLeaf),
		ShadowInSourceTree: isTrue(shadowInSourceTree),
		ShadowLeaf:         isTrue(shadowLeaf),
		SameBounds:         isTrue(sameBounds),
	}, nil
}

// isTrue reads a catalog answer that is NULL for a relation that is gone.
func isTrue(b *bool) bool { return b != nil && *b }

// partitionPairSQL answers, for the tree root $1, whether $4.$5 still names
// it, whether relation $2 is a leaf partition under it, whether relation $3
// is a partition under it, whether $3 is a leaf partition at all, and
// whether the two carry the same partition bounds from the leaf up to the
// root, level by level. Every catalog name and operator is qualified, as
// the session's pinned path already makes them resolve (CO-9).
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

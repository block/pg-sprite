package decode

import (
	"context"
	"errors"
	"fmt"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// ErrSourceTreeChanged is returned when a partition tree's stream decodes a
// change to a relation that was not a leaf partition of the tree when the
// stream opened: a partition attached or created since, or one moved in
// from another tree. Partition maintenance is DDL, which logical decoding
// does not carry, so the stream cannot tell which rows the new leaf holds
// against the copy; it stops rather than guess, and the route's resume path
// decides what to do with the shadow tree.
var ErrSourceTreeChanged = errors.New("the source partition tree changed under the stream")

// leafTarget is what a leaf partition's relation message is checked
// against: the leaf's name and OID as the tree read found them, in the
// tree's schema, keyed by the root's primary-key column, which every
// partition of the tree carries.
type leafTarget struct {
	schema, table, pkColumn string
	oid                     uint32
}

func (l leafTarget) Schema() string   { return l.schema }
func (l leafTarget) Table() string    { return l.table }
func (l leafTarget) OID() uint32      { return l.oid }
func (l leafTarget) PKColumn() string { return l.pkColumn }

// treeLeavesSQL reads, for the tree root $1 in schema $2, whether the root
// is still a partitioned table and every leaf partition under it in that
// schema, by OID and name. A publication of the root without
// publish_via_partition_root reports each change under its leaf, so these
// are the relations the stream may decode. The tree is walked through
// pg_inherits, which locks no relation of it, rather than through
// pg_partition_tree, which takes ACCESS SHARE on every one: the swap's
// drain opens its stream while the swap holds ACCESS EXCLUSIVE on the
// tree. A partition whose detach is pending is no longer the tree's, as
// pg_partition_tree also reports. A plain table has no partitions, so the
// one under a partitioned table is a leaf. Every catalog name and operator
// is qualified, so the read does not depend on the catalog session's
// search_path (CO-9).
const treeLeavesSQL = `
	WITH RECURSIVE tree(relid) AS (
		SELECT $1::pg_catalog.oid
		UNION ALL
		SELECT i.inhrelid
		  FROM pg_catalog.pg_inherits i
		  JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		 WHERE NOT i.inhdetachpending
	)
	SELECT
		(SELECT r.relkind OPERATOR(pg_catalog.=) 'p'
		   FROM pg_catalog.pg_class r
		  WHERE r.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid),
		COALESCE(pg_catalog.array_agg(c.oid ORDER BY c.relname), '{}'),
		COALESCE(pg_catalog.array_agg(c.relname::pg_catalog.text ORDER BY c.relname), '{}')
	  FROM tree t
	  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
	  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	 WHERE c.relkind OPERATOR(pg_catalog.=) 'r' AND n.nspname OPERATOR(pg_catalog.=) $2`

// readTreeLeaves returns the leaf partitions of the target's tree, OID to
// name, as the catalog session sees them now. A root that is no longer the
// partitioned table the target was proven for is refused: the stream would
// otherwise accept no relation at all and report every change as a tree
// change.
func readTreeLeaves(ctx context.Context, catalog dbconn.RowQuerier, target preflight.CopySwapTarget) (map[uint32]string, error) {
	var partitioned *bool
	var oids []uint32
	var names []string
	err := catalog.QueryRow(ctx, treeLeavesSQL, target.OID(), target.Schema()).Scan(&partitioned, &oids, &names)
	if err != nil {
		return nil, fmt.Errorf("read the leaf partitions of %s.%s: %w", target.Schema(), target.Table(), err)
	}
	if partitioned == nil || !*partitioned {
		return nil, fmt.Errorf("%w: ST-3: relation %d is not the partitioned table %s.%s was proven as",
			ErrInvariantViolation, target.OID(), target.Schema(), target.Table())
	}
	leaves := make(map[uint32]string, len(oids))
	for i, oid := range oids {
		leaves[oid] = names[i]
	}
	return leaves, nil
}

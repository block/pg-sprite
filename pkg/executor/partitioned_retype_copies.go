package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// The index copies an online retype of a partitioned table's column stands
// on. ALTER COLUMN TYPE relabels a binary-coercible column of a plain table
// in place, keeping its indexes, but on a partitioned table it rebuilds
// every index attached to a partitioned index that reads the column, under
// ACCESS EXCLUSIVE on the whole tree. A standalone index on a partition, one
// attached to nothing, is relabeled in place like a plain table's. So the
// retype first gives every leaf partition a standalone copy of its index,
// built concurrently while writes go on; a later brief transaction drops the
// partitioned index, retypes the column, creates the partitioned index again
// with ON ONLY, and attaches the copies to it, which rebuilds nothing.
//
// A copy has the definition the partitioned index gives its partition
// (statement.PartitionIndex), under a name derived from the partitioned
// index and the partition, so a rerun finds the copy an earlier run built,
// and an invalid one under the name, left by a build that did not finish, is
// proven abandoned and dropped before it is built again. The copies are
// built while the partitioned index still enforces what it enforces, so a
// unique index's partitions are unique throughout.

// retypeCopyNamePrefix starts the name of every copy, so an operator can
// tell the copies a stopped retype left from the table's own indexes.
const retypeCopyNamePrefix = "pgsprite_retype_"

// retypeCopyDigestHexLen is how many hex characters of the partitioned
// index name's digest a copy's name carries.
const retypeCopyDigestHexLen = 16

// ErrRetypeIndexShape is returned for an index the retype cannot copy
// partition by partition: one that is not a partitioned index, an invalid
// one, whose partitions do not all have an index attached, or one that
// backs a constraint, whose partitions' indexes back constraints of their
// own that a copy would not. It is also returned for a tree with an index
// whose role or setting the copy that replaces it would not carry. The
// column keeps its type.
var ErrRetypeIndexShape = errors.New("the index is not a partitioned index the retype can copy partition by partition")

// retypeIndexCopy is the standalone copy of one leaf partition's index.
type retypeIndexCopy struct {
	partition partitionNode
	index     relationFacts
	// built is whether this run built the copy, rather than finding the one
	// an earlier run built.
	built bool
}

// retypeCopyName is the name of the copy of the partitioned index
// schema.parentIndex on the partition with the given OID: the prefix, a
// digest of the partitioned index's quoted, schema-qualified name, and the
// partition's OID. It always fits the identifier limit, and two partitioned
// indexes over one partition copy to different names on it, also when they
// share a name in two schemas.
func retypeCopyName(schema, parentIndex string, partitionOID uint32) string {
	digest := sha256.Sum256([]byte(pgx.Identifier{schema, parentIndex}.Sanitize()))
	return retypeCopyNamePrefix + hex.EncodeToString(digest[:])[:retypeCopyDigestHexLen] +
		"_p" + strconv.FormatUint(uint64(partitionOID), 10)
}

// retypeIndexCopier builds the copies of one partitioned index.
type retypeIndexCopier struct {
	tx      briefTx
	pool    *pgxpool.Pool
	budget  ConcurrentBudget
	tracker *progress.Tracker
	// parent is the partitioned index as read when the run began, and
	// rootKey its definition key, which every copy's must equal.
	parent  relationFacts
	rootKey string
}

// buildRetypeIndexCopies gives every leaf partition under the partitioned
// index schema.index, at every depth, a valid standalone copy of the index
// attached to it, building each one concurrently under budget, and returns
// them in tree order. A copy an earlier run built is found and kept. The
// caller holds the partitioned table's lock, so the tree it lists is the
// tree the retype changes. Before it builds anything, it refuses an index
// ErrRetypeIndexShape describes, a tree holding a foreign table or a
// partition whose detach has not finished, and a copy's name held on any
// leaf by something that is not a copy. A stop after the first build
// returns the copies finished so far.
func buildRetypeIndexCopies(ctx context.Context, pool *pgxpool.Pool, schema, index string, b ConcurrentBudget, tracker *progress.Tracker) ([]retypeIndexCopy, error) {
	c := retypeIndexCopier{tx: briefTx{pool: pool}, pool: pool, budget: b, tracker: tracker}
	tree, err := c.readParent(ctx, schema, index)
	if err != nil {
		return nil, err
	}
	leaves := slices.DeleteFunc(slices.Clone(tree), partitionNode.subPartitioned)
	// Every leaf's name is judged before the first build, so a name taken
	// on a late leaf does not leave the early leaves built for nothing.
	for _, node := range leaves {
		if _, _, err := c.findCopy(ctx, node, c.copyName(node)); err != nil {
			return nil, err
		}
	}
	var copies []retypeIndexCopy
	for _, node := range leaves {
		cp, err := c.copyLeaf(ctx, node)
		if err != nil {
			return copies, err
		}
		copies = append(copies, cp)
	}
	return copies, nil
}

// readParent reads the partitioned index and lists the tree under its table,
// refusing what buildRetypeIndexCopies refuses.
func (c *retypeIndexCopier) readParent(ctx context.Context, schema, index string) ([]partitionNode, error) {
	var tree []partitionNode
	err := c.tx.read(ctx, "read the partitioned index "+qualifiedName(schema, index), func(ctx context.Context, q querier) error {
		parent, found, err := relationByName(ctx, q, schema, index)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: there is no relation %s", ErrRetypeIndexShape, qualifiedName(schema, index))
		}
		if err := requireRetypeCopyable(parent); err != nil {
			return err
		}
		if err := requireDefaultTablespace(ctx, q, parent); err != nil {
			return err
		}
		key, err := parent.definitionKey()
		if err != nil {
			return err
		}
		if tree, err = listPartitionTree(ctx, q, parent.tableOID); err != nil {
			return err
		}
		c.parent, c.rootKey = parent, key
		return nil
	})
	if err != nil {
		return nil, err
	}
	table := qualifiedName(c.parent.schema, c.parent.tableName)
	if foreign := foreignPartitions(tree); len(foreign) > 0 {
		return nil, fmt.Errorf("%w: %s under %s", ErrForeignTablePartition, strings.Join(foreign, ", "), table)
	}
	if pending := detachPendingPartitions(tree); len(pending) > 0 {
		return nil, fmt.Errorf("%w: %s under %s; finish each detach with ALTER TABLE ... DETACH PARTITION ... FINALIZE, then rerun",
			ErrPartitionDetachPending, strings.Join(pending, ", "), table)
	}
	return tree, nil
}

// retypeIndexTablespacesQuery reads the session's default_tablespace and
// the database's default tablespace, and names each index in the
// partitioned index's tree, itself and every index attached under it at any
// depth, that is not in the database's default tablespace.
const retypeIndexTablespacesQuery = `
	WITH RECURSIVE tree(oid) AS (
	    SELECT $1::pg_catalog.oid
	    UNION ALL
	    SELECT h.inhrelid
	      FROM pg_catalog.pg_inherits h
	      JOIN tree ON h.inhparent OPERATOR(pg_catalog.=) tree.oid
	)
	SELECT pg_catalog.current_setting('default_tablespace'),
	       (SELECT t.spcname
	          FROM pg_catalog.pg_database d
	          JOIN pg_catalog.pg_tablespace t ON t.oid OPERATOR(pg_catalog.=) d.dattablespace
	         WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()),
	       COALESCE(pg_catalog.array_agg(c.oid::pg_catalog.regclass::pg_catalog.text ORDER BY c.oid)
	                FILTER (WHERE c.reltablespace OPERATOR(pg_catalog.<>) 0), '{}')
	  FROM tree
	  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.oid`

// requireDefaultTablespace refuses a partitioned index that a copy would
// move between tablespaces. The definition a copy is built from never names
// a tablespace, so a copy lands in the session's default_tablespace, and
// after the swap it stands where the attached index it replaces stood. That
// is the same place only when the attached indexes are in the database's
// default tablespace and default_tablespace is unset or names that
// tablespace.
func requireDefaultTablespace(ctx context.Context, q querier, parent relationFacts) error {
	var (
		sessionDefault, databaseDefault string
		elsewhere                       []string
	)
	if err := q.QueryRow(ctx, retypeIndexTablespacesQuery, parent.oid).Scan(&sessionDefault, &databaseDefault, &elsewhere); err != nil {
		return fmt.Errorf("read the tablespaces of the indexes under %s: %w", qualifiedName(parent.schema, parent.name), err)
	}
	if len(elsewhere) > 0 {
		return fmt.Errorf("%w: %s are not in the database's default tablespace, and a copy would be built in another",
			ErrRetypeIndexShape, strings.Join(elsewhere, ", "))
	}
	if sessionDefault != "" && sessionDefault != databaseDefault {
		return fmt.Errorf("%w: default_tablespace is %q, so every copy of %s would be built there instead of where the index it replaces is",
			ErrRetypeIndexShape, sessionDefault, qualifiedName(parent.schema, parent.name))
	}
	return nil
}

// requireRetypeCopyable refuses an index ErrRetypeIndexShape describes.
func requireRetypeCopyable(r relationFacts) error {
	name := qualifiedName(r.schema, r.name)
	switch {
	case !r.isPartitionedIndex():
		return fmt.Errorf("%w: %s is %s", ErrRetypeIndexShape, name, describeRelation(r))
	case r.isPartition:
		return fmt.Errorf("%w: %s is attached to another partitioned index; copy the index of the partitioned table at the root", ErrRetypeIndexShape, name)
	case !r.valid:
		return fmt.Errorf("%w: %s is invalid, so a partition has no index attached under it", ErrRetypeIndexShape, name)
	case r.backsConstraint:
		return fmt.Errorf("%w: %s backs a constraint", ErrRetypeIndexShape, name)
	default:
		return nil
	}
}

// copyName is the name of the leaf partition's copy of the partitioned
// index.
func (c *retypeIndexCopier) copyName(node partitionNode) string {
	return retypeCopyName(c.parent.schema, c.parent.name, node.oid)
}

// copyLeaf gives the leaf partition its copy: the one under the derived name
// when an earlier run built it, or a new concurrent build, after any debris
// of an earlier build is proven abandoned and dropped.
func (c *retypeIndexCopier) copyLeaf(ctx context.Context, node partitionNode) (retypeIndexCopy, error) {
	name := c.copyName(node)
	found, debris, err := c.findCopy(ctx, node, name)
	if err != nil {
		return retypeIndexCopy{}, err
	}
	if found.oid != 0 {
		return retypeIndexCopy{partition: node, index: found}, nil
	}
	buildSQL, err := statement.PartitionIndex(c.parent.def, node.schema, node.name, name, statement.PartitionIndexConcurrently)
	if err != nil {
		return retypeIndexCopy{}, fmt.Errorf("make the copy statement for partition %s: %w", node.qualified(), err)
	}
	// The tree was listed when the run began. A partition renamed, detached,
	// or replaced since must not be given a copy under the name it used to
	// have (INV: ST-7), and the build asserts the same identity on its own
	// session.
	err = c.tx.read(ctx, "prove partition "+node.qualified()+" is still in the tree", func(ctx context.Context, q querier) error {
		return proveNodeIn(ctx, q, node)
	})
	if err != nil {
		return retypeIndexCopy{}, err
	}
	if debris {
		if _, err := recoverAbandonedIndex(ctx, c.pool, buildSQL, c.budget, recoveryPool{
			minConns: dropRecoveryMinConns,
			sessions: "recovery session and drop session",
		}, nil); err != nil {
			return retypeIndexCopy{}, fmt.Errorf("recover the invalid index %s on partition %s: %w",
				qualifiedName(node.schema, name), node.qualified(), err)
		}
	}
	built, err := buildIndexConcurrentlyOn(ctx, c.pool, buildSQL, c.budget, c.tracker, node.oid)
	if err != nil {
		return retypeIndexCopy{}, fmt.Errorf("build the copy of the index of partition %s: %w", node.qualified(), err)
	}
	idx, err := readBuiltIndex(ctx, c.tx, node, name, built.IndexOID)
	if err != nil {
		return retypeIndexCopy{}, err
	}
	return retypeIndexCopy{partition: node, index: idx, built: true}, nil
}

// findCopy reads the relation under the copy's name on the partition. It
// returns the copy when it is a valid index of the partitioned index's
// definition on the partition, attached to nothing, and says when the build
// must first remove debris: an invalid such index under the name, or one an
// earlier recovery quarantined on the partition. Anything else under the
// name is refused with ErrPartitionedIndexNameTaken.
func (c *retypeIndexCopier) findCopy(ctx context.Context, node partitionNode, name string) (relationFacts, bool, error) {
	var (
		occupant   relationFacts
		occupied   bool
		quarantine []invalidIndex
	)
	err := c.tx.read(ctx, "inspect the copy on partition "+node.qualified(), func(ctx context.Context, q querier) error {
		var err error
		if occupant, occupied, err = relationByName(ctx, q, node.schema, name); err != nil || occupied {
			return err
		}
		quarantine, err = listDroppableQuarantinedIndexes(ctx, q, indexTarget{tableOID: node.oid, schema: node.schema, table: node.name})
		return err
	})
	if err != nil {
		return relationFacts{}, false, err
	}
	if !occupied {
		return relationFacts{}, len(quarantine) > 0, nil
	}
	state, err := judgeIndexOccupant(occupant, node, "i", c.rootKey)
	if err != nil {
		return relationFacts{}, false, err
	}
	if state == occupantUsable {
		return occupant, false, nil
	}
	return relationFacts{}, true, nil
}

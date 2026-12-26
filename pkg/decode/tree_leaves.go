package decode

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// ErrSourceTreeChanged is returned when a partition tree's stream decodes a
// change to a relation that is not one of the run's leaf partitions, or
// when a stream of the run opens on a tree whose leaves are no longer the
// run's: a partition attached or created since, one moved in from another
// tree, or one detached, dropped, or renamed. Partition maintenance is DDL,
// which logical decoding does not carry, so the stream cannot tell which
// rows a new leaf holds against the copy; it stops rather than guess, and
// the route's resume path decides what to do with the shadow tree.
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

// treeLeavesSQL reads, for the tree root $1 proven as $2.$3, whether that
// OID is still a partitioned table under that name that is no partition
// itself, and every partition under it, leaf or not, in any schema: its
// OID, name, schema, whether it is a leaf, and the
// xmin of the pg_inherits row that attaches it to its parent. A
// publication of the root without publish_via_partition_root reports each
// change under its leaf, so the leaves are the relations the stream may
// decode. A partition detached and attached again gets a new pg_inherits
// row, so its attachment's xmin tells it apart from the one the run read;
// the system column keeps its raw value when the row is frozen. Every
// catalog name and operator is qualified, so the read does not depend on
// the catalog session's search_path (CO-9).
const treeLeavesSQL = `
	SELECT
		(SELECT r.relkind OPERATOR(pg_catalog.=) 'p'
		        AND NOT r.relispartition
		        AND r.relname OPERATOR(pg_catalog.=) $3
		        AND rn.nspname OPERATOR(pg_catalog.=) $2
		   FROM pg_catalog.pg_class r
		   JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		  WHERE r.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid),
		COALESCE(pg_catalog.array_agg(c.oid ORDER BY c.oid), '{}'),
		COALESCE(pg_catalog.array_agg(c.relname::pg_catalog.text ORDER BY c.oid), '{}'),
		COALESCE(pg_catalog.array_agg(n.nspname::pg_catalog.text ORDER BY c.oid), '{}'),
		COALESCE(pg_catalog.array_agg(t.isleaf ORDER BY c.oid), '{}'),
		COALESCE(pg_catalog.array_agg(i.xmin::pg_catalog.text::pg_catalog.int8 ORDER BY c.oid), '{}')
	  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
	  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
	  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	  JOIN pg_catalog.pg_inherits i ON i.inhrelid OPERATOR(pg_catalog.=) t.relid
	 WHERE t.level OPERATOR(pg_catalog.>) 0`

// TreeLeaves is a partition tree's leaf partitions, OID to name, as one
// read of the catalog found them, with the target the read was for. A run
// reads it once, for the leaves its copy covers, and opens every stream of
// the run with it, so a leaf attached, created, or replaced at any point of
// the run stops the stream rather than joining it.
type TreeLeaves struct {
	// target is the tree's root the leaves were read for.
	target preflight.CopySwapTarget
	byOID  map[uint32]string
	// partitions holds every partition under the root, leaf or not, by
	// OID; a detach and attach of any of them, which logical decoding
	// does not carry, shows as a new attachment.
	partitions map[uint32]partition
}

// partition is one partition of a tree as a leaf read found it: its name
// and the xmin of the pg_inherits row that attaches it to its parent.
type partition struct {
	name       string
	attachment int64
}

// treeMember is one row of treeLeavesSQL's partitions.
type treeMember struct {
	oid          uint32
	name, schema string
	leaf         bool
	attachment   int64
}

// ReadTreeLeaves reads the leaf partitions of the tree target is the root
// of, as the catalog session sees them now. A target that is not a tree's
// root, and a root that is no longer the partitioned table the target was
// proven for, by OID, schema, and name, and not itself a partition, are
// refused: a stream would otherwise accept no relation at
// all and report every change as a tree change. A partition in another
// schema than the root's is ErrSourceTreeChanged: the tree check refuses
// it, so it was attached since, and its rows are not the copy's. No leaf
// is a foreign table, which PostgreSQL refuses under the root's primary
// key.
func ReadTreeLeaves(ctx context.Context, catalog dbconn.RowQuerier, target preflight.CopySwapTarget) (TreeLeaves, error) {
	if !target.Tree() {
		return TreeLeaves{}, fmt.Errorf("%w: ST-3: %s.%s is not a partition tree's root", ErrInvariantViolation, target.Schema(), target.Table())
	}
	members, err := readTreeMembers(ctx, catalog, target)
	if err != nil {
		return TreeLeaves{}, err
	}
	if outside := membersOutsideRun(members, target.Schema()); len(outside) > 0 {
		return TreeLeaves{}, fmt.Errorf("%w: the tree rooted at %s.%s holds partitions a run cannot copy: %s",
			ErrSourceTreeChanged, target.Schema(), target.Table(), strings.Join(outside, "; "))
	}
	leaves := TreeLeaves{target: target, byOID: make(map[uint32]string), partitions: make(map[uint32]partition, len(members))}
	for _, m := range members {
		leaves.partitions[m.oid] = partition{name: m.name, attachment: m.attachment}
		if m.leaf {
			leaves.byOID[m.oid] = m.name
		}
	}
	return leaves, nil
}

// readTreeMembers reads every partition of the tree target is the root of
// with treeLeavesSQL, refusing a root that is no longer the one proven.
func readTreeMembers(ctx context.Context, catalog dbconn.RowQuerier, target preflight.CopySwapTarget) ([]treeMember, error) {
	var rootProven *bool
	var oids []uint32
	var names, schemas []string
	var leaf []bool
	var attachments []int64
	err := catalog.QueryRow(ctx, treeLeavesSQL, target.OID(), target.Schema(), target.Table()).
		Scan(&rootProven, &oids, &names, &schemas, &leaf, &attachments)
	if err != nil {
		return nil, fmt.Errorf("read the leaf partitions of %s.%s: %w", target.Schema(), target.Table(), err)
	}
	if rootProven == nil || !*rootProven {
		return nil, fmt.Errorf("%w: ST-3: relation %d is no longer the partitioned table %s.%s it was proven as",
			ErrInvariantViolation, target.OID(), target.Schema(), target.Table())
	}
	members := make([]treeMember, len(oids))
	for i, oid := range oids {
		members[i] = treeMember{oid: oid, name: names[i], schema: schemas[i], leaf: leaf[i], attachment: attachments[i]}
	}
	return members, nil
}

// membersOutsideRun names each partition of members outside schema, the
// root's, which a run cannot copy.
func membersOutsideRun(members []treeMember, schema string) []string {
	var named []string
	for _, m := range members {
		if m.schema != schema {
			named = append(named, fmt.Sprintf("%s.%s (OID %d) is outside the root's schema", m.schema, m.name, m.oid))
		}
	}
	return named
}

// requireRunLeaves reads the leaves of the tree leaves were read for and
// refuses with ErrSourceTreeChanged, naming each difference, when they are
// not the run's leaves, or when a partition of the run, leaf or not, was
// detached and attached again since: rows written to it while it was
// detached never reached the slot.
func requireRunLeaves(ctx context.Context, catalog dbconn.RowQuerier, leaves TreeLeaves) error {
	now, err := ReadTreeLeaves(ctx, catalog, leaves.target)
	if err != nil {
		return err
	}
	changes := append(leavesNotIn(now, leaves, "is a leaf now"), leavesNotIn(leaves, now, "was a leaf of the run")...)
	changes = append(changes, reattached(leaves, now)...)
	if len(changes) > 0 {
		return fmt.Errorf("%w: the leaves of the tree rooted at %s.%s are not the run's: %s",
			ErrSourceTreeChanged, leaves.target.Schema(), leaves.target.Table(), strings.Join(changes, "; "))
	}
	return nil
}

// leavesNotIn names, in OID order, each leaf of from that other does not
// hold under the same OID and name, as "name (OID n) " followed by state.
func leavesNotIn(from, other TreeLeaves, state string) []string {
	var named []string
	for _, oid := range sortedOIDs(from.byOID) {
		if other.byOID[oid] != from.byOID[oid] {
			named = append(named, fmt.Sprintf("%s (OID %d) %s", from.byOID[oid], oid, state))
		}
	}
	return named
}

// reattached names, in OID order, each partition of run that now is
// attached by another pg_inherits row than the one run read.
func reattached(run, now TreeLeaves) []string {
	var named []string
	for _, oid := range sortedOIDs(run.partitions) {
		current, ok := now.partitions[oid]
		if ok && current.attachment != run.partitions[oid].attachment {
			named = append(named, fmt.Sprintf("%s (OID %d) was detached and attached again", current.name, oid))
		}
	}
	return named
}

// sortedOIDs is the keys of an OID-keyed map in ascending order.
func sortedOIDs[V any](byOID map[uint32]V) []uint32 {
	return slices.Sorted(maps.Keys(byOID))
}

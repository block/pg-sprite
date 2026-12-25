// This file is what an online partitioned retype reports when it stops
// after reading the partitioned indexes it carries across. It drops no copy
// on a stop: a rerun of the same statement reuses them, and pg-sprite cannot
// tell a run its caller abandons from one that will be run again. So it names
// each copy that stands on its partition, read back from the catalog, with
// the statement that removes it, as typed fields a caller reads without
// parsing the error text.

package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PartitionedRetypeCopy is one index copy a stopped online partitioned
// retype left standing on its leaf partition, with the statement that
// removes it.
type PartitionedRetypeCopy struct {
	// Schema, Index, and Table name the copy and the partition it is on, as
	// the catalog stores them.
	Schema string
	Index  string
	Table  string
	// OID is the copy's pg_class OID.
	OID uint32
	// Drop is DROP INDEX CONCURRENTLY with the copy's schema-qualified name,
	// every identifier quoted. Run it only once no retype of the table is
	// running.
	Drop string
}

// retypeCopyLeft is the PartitionedRetypeCopy for the copy idx.
func retypeCopyLeft(idx relationFacts) PartitionedRetypeCopy {
	return PartitionedRetypeCopy{
		Schema: idx.schema, Index: idx.name, Table: idx.tableName, OID: idx.oid,
		Drop: "DROP INDEX CONCURRENTLY " + pgx.Identifier{idx.schema, idx.name}.Sanitize(),
	}
}

// PartitionedRetypeStoppedError is the online partitioned retype's error
// when it stopped with index copies standing on the partitions. It matches
// what Err matches, so its outcome code is Err's, and Copies names each copy
// with the DROP INDEX CONCURRENTLY that removes it.
type PartitionedRetypeStoppedError struct {
	// Err is the error the retype stopped with.
	Err error
	// Copies lists, in tree order, each copy of a partitioned index the
	// retype carries across that stands on its leaf partition, attached to
	// nothing, valid or not, with that index's definition: the copies this
	// run built or found, and any an earlier run left that this run had not
	// reached. It also lists any index a recovery quarantined on such a
	// partition, and, after those, a copy this run built or found whose
	// partition has left the tree. A rerun of the same statement reuses each
	// valid copy on a partition still in the tree, and drops the
	// quarantined ones.
	Copies []PartitionedRetypeCopy
	// ReadBack is why Copies may be incomplete or name a copy already gone:
	// the catalog could not be read, so Copies lists the copies this run
	// built or found. Nil when the catalog was read.
	ReadBack error
}

// Error is Err's text.
func (e *PartitionedRetypeStoppedError) Error() string { return e.Err.Error() }

// Unwrap returns Err.
func (e *PartitionedRetypeStoppedError) Unwrap() error { return e.Err }

// retypeStop is what the retype knows of its copies when it stops: the
// partitioned indexes it read when the run began, and the copies it built
// or found since.
type retypeStop struct {
	roots []retypeIndexNode
	known []retypeIndexCopy
}

// withCopies wraps err in a *PartitionedRetypeStoppedError naming the copies
// that stand. It only reads the catalog, on a context detached from the
// caller's and capped at sessionCleanupTimeout. A retype stopped before it
// read its partitioned indexes, or with no copy standing, returns err as it
// is.
func (s retypeStop) withCopies(ctx context.Context, pool *pgxpool.Pool, err error) error {
	if len(s.roots) == 0 {
		return err
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	copies, readErr := s.standingCopies(readCtx, briefTx{pool: pool})
	if len(copies) == 0 && readErr == nil {
		return err
	}
	return &PartitionedRetypeStoppedError{Err: err, Copies: copies, ReadBack: readErr}
}

// standingCopies reads, for each partitioned index, the index under its copy
// name on each leaf partition the tree holds now, keeping each one that is a
// copy of that partitioned index (standingCopiesOf), then each copy the run
// built or found that still stands where it was built though its partition
// left the tree. When the read fails, the copies the run built or found are
// returned with the error.
func (s retypeStop) standingCopies(ctx context.Context, tx briefTx) ([]PartitionedRetypeCopy, error) {
	var out []PartitionedRetypeCopy
	err := tx.read(ctx, "read back the index copies the retype left", func(ctx context.Context, q querier) error {
		out = nil
		// A leaf's quarantined indexes are read for every partitioned
		// index over it, and listed once.
		listed := map[uint32]bool{}
		for _, root := range s.roots {
			copies, err := standingCopiesOf(ctx, q, root)
			if err != nil {
				return err
			}
			out = appendUnlisted(out, listed, copies)
		}
		left, err := s.knownCopiesOutsideTheTree(ctx, q, listed)
		out = append(out, left...)
		return err
	})
	if err == nil {
		return out, nil
	}
	out = nil
	for _, cp := range s.known {
		out = append(out, retypeCopyLeft(cp.index))
	}
	return out, err
}

// appendUnlisted appends to out each of copies whose OID listed lacks, and
// records it in listed.
func appendUnlisted(out []PartitionedRetypeCopy, listed map[uint32]bool, copies []PartitionedRetypeCopy) []PartitionedRetypeCopy {
	for _, cp := range copies {
		if !listed[cp.OID] {
			listed[cp.OID] = true
			out = append(out, cp)
		}
	}
	return out
}

// standingCopiesOf reads, in tree order, the copies of the partitioned index
// root that stand on the leaf partitions its table holds now: an index
// under the copy name that judgeIndexOccupant takes for a copy of root's
// definition, valid or not, and any index a recovery quarantined on such a
// partition, which a rerun's copy step drops. An index of another
// definition, or one that backs a constraint, under the copy name is not
// the retype's and is left out. A root that is gone fails the read, since
// its definition decides which occupant is a copy.
func standingCopiesOf(ctx context.Context, q querier, root retypeIndexNode) ([]PartitionedRetypeCopy, error) {
	facts, found, err := relationByOID(ctx, q, root.oid)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: index %s is gone", ErrRetypeTreeChanged, root.qualified())
	}
	key, err := facts.definitionKey()
	if err != nil {
		return nil, err
	}
	r := copyReader{q: q, root: root, key: key}
	tree, err := listPartitionTree(ctx, q, root.tableOID)
	if err != nil {
		return nil, err
	}
	var out []PartitionedRetypeCopy
	for _, node := range tree {
		if node.subPartitioned() {
			continue
		}
		copies, err := r.onLeaf(ctx, node)
		if err != nil {
			return nil, err
		}
		out = append(out, copies...)
	}
	return out, nil
}

// copyReader reads back, on q, the copies of the partitioned index root,
// whose definition key is key.
type copyReader struct {
	q    querier
	root retypeIndexNode
	key  string
}

// onLeaf reads the copy of the root under its copy name on the leaf node,
// when the occupant is one, and the indexes a recovery quarantined there.
func (r copyReader) onLeaf(ctx context.Context, node partitionNode) ([]PartitionedRetypeCopy, error) {
	var out []PartitionedRetypeCopy
	cur, found, err := relationByName(ctx, r.q, node.schema, retypeCopyName(r.root.schema, r.root.name, node.oid))
	if err != nil {
		return nil, err
	}
	if found {
		_, err := judgeIndexOccupant(cur, node, "i", r.key)
		switch {
		case err == nil:
			out = append(out, retypeCopyLeft(cur))
		case !errors.Is(err, ErrPartitionedIndexNameTaken):
			return nil, err
		}
	}
	quarantined, err := listDroppableQuarantinedIndexes(ctx, r.q, indexTarget{tableOID: node.oid, schema: node.schema, table: node.name})
	if err != nil {
		return nil, err
	}
	for _, entry := range quarantined {
		out = append(out, retypeCopyLeft(relationFacts{oid: entry.oid, schema: node.schema, name: quarantineName(entry.oid), tableName: node.name}))
	}
	return out, nil
}

// knownCopiesOutsideTheTree reads again, by OID, each copy the run built or
// found whose OID listed, the copies read through the tree, lacks, and
// keeps those still standing on the partition they were built on, attached
// to nothing: the copies on a partition detached since.
func (s retypeStop) knownCopiesOutsideTheTree(ctx context.Context, q querier, listed map[uint32]bool) ([]PartitionedRetypeCopy, error) {
	var out []PartitionedRetypeCopy
	for _, cp := range s.known {
		if listed[cp.index.oid] {
			continue
		}
		cur, found, err := relationByOID(ctx, q, cp.index.oid)
		if err != nil {
			return nil, err
		}
		if found && standsOn(cur, cp.partition) {
			out = append(out, retypeCopyLeft(cur))
		}
	}
	return out, nil
}

// standsOn reports whether idx is an index on the partition node attached
// to no partitioned index.
func standsOn(idx relationFacts, node partitionNode) bool {
	if idx.relkind != "i" || idx.isPartition {
		return false
	}
	return idx.tableOID == node.oid
}

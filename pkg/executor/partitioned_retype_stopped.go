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
	// nothing, valid or not: the copies this run built or found, and any an
	// earlier run left that this run had not reached. A rerun of the same
	// statement reuses each valid one.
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
// name on each leaf partition the tree holds now, and keeps those that are
// an index on that partition attached to nothing. When the read fails, the
// copies the run built or found are returned with the error.
func (s retypeStop) standingCopies(ctx context.Context, tx briefTx) ([]PartitionedRetypeCopy, error) {
	var out []PartitionedRetypeCopy
	err := tx.read(ctx, "read back the index copies the retype left", func(ctx context.Context, q querier) error {
		out = nil
		for _, root := range s.roots {
			copies, err := standingCopiesOf(ctx, q, root)
			if err != nil {
				return err
			}
			out = append(out, copies...)
		}
		return nil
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

// standingCopiesOf reads the copies of the partitioned index root that
// stand on the leaf partitions its table holds now, in tree order.
func standingCopiesOf(ctx context.Context, q querier, root retypeIndexNode) ([]PartitionedRetypeCopy, error) {
	tree, err := listPartitionTree(ctx, q, root.tableOID)
	if err != nil {
		return nil, err
	}
	var out []PartitionedRetypeCopy
	for _, node := range tree {
		if node.subPartitioned() {
			continue
		}
		cur, found, err := relationByName(ctx, q, node.schema, retypeCopyName(root.schema, root.name, node.oid))
		if err != nil {
			return nil, err
		}
		if found && standsOn(cur, node) {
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

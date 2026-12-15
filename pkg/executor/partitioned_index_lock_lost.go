// This file is what a partitioned index build reports when its table lock
// was lost while it ran or while it cleaned up after a stop. A lost lock
// voids the exclusion every drop relies on, so the build drops nothing then:
// not the data-fault unwind, not the cleanup after a cancel. What it created
// and left therefore stays, and the build names each such index, read back
// from the catalog by identity, with the statement that removes it, as typed
// fields an orchestrator reads without parsing the error text.

package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// PartitionedIndexLeftover is one index a partitioned index build created
// and left in place, with the statement that removes it.
type PartitionedIndexLeftover struct {
	// Schema, Index, and Table name the index and the table it is on, as
	// the catalog stores them.
	Schema string
	Index  string
	Table  string
	// OID is the index's pg_class OID when the build read it back.
	OID uint32
	// Partitioned is true for a partitioned table's ON ONLY index, which
	// only a plain DROP INDEX removes, and false for a leaf partition's
	// invalid index, which DROP INDEX CONCURRENTLY removes without blocking
	// the partition's writes.
	Partitioned bool
	// Drop is the statement that removes the index, every identifier
	// quoted. Run it only once no build of the index is running.
	Drop string
}

// PartitionedIndexLockLostError is the partitioned index build's error when
// its table lock was lost. It matches ErrInvariantViolation and
// dbconn.ErrTableLockLost through Err, so its code is invariant-violation,
// and it drops nothing: Leftovers names each index the run created that is
// still in place and invalid, with its DROP statement.
type PartitionedIndexLockLostError struct {
	// Err is the lock-loss error: it matches ErrInvariantViolation,
	// dbconn.ErrTableLockLost, and the session's own loss.
	Err error
	// Step is the error the build was stopped with when the lock went:
	// often the cancel the lost lock caused, an *InvalidIndexError, or a
	// data fault. It is reached through this field and not through Unwrap,
	// so its own code and type never route an outcome the lost lock voids.
	Step error
	// Leftovers lists the ON ONLY indexes not yet attached (the parent's,
	// created or resumed, then each sub-partitioned partition's) and the
	// failed partition build's own invalid index, each one read back as
	// present and invalid.
	Leftovers []PartitionedIndexLeftover
	// ReadBack is why Leftovers may be incomplete or name an index already
	// gone: the read-back failed, so every candidate is listed. Nil when
	// the catalog was read.
	ReadBack error
}

// Error names the lost lock and the step's error, as Err already does, and
// each leftover with the statement that removes it.
func (e *PartitionedIndexLockLostError) Error() string {
	var b strings.Builder
	b.WriteString(e.Err.Error())
	if len(e.Leftovers) > 0 {
		drops := make([]string, 0, len(e.Leftovers))
		for _, l := range e.Leftovers {
			drops = append(drops, l.Drop)
		}
		fmt.Fprintf(&b, "; without the lock the build dropped nothing, and it leaves the indexes it created: remove them with %s, or run the same statement again to resume",
			strings.Join(drops, "; "))
	}
	if e.ReadBack != nil {
		fmt.Fprintf(&b, "; the leftovers could not be read back, so some may already be gone: %v", e.ReadBack)
	}
	return b.String()
}

// Unwrap returns the lock-loss error only.
func (e *PartitionedIndexLockLostError) Unwrap() error { return e.Err }

// withLockLostLeftovers wraps err, a lost lock's error from
// runUnderParentLockThen, in a *PartitionedIndexLockLostError naming what
// this run created and left; stepErr is the body's error. It only reads the
// catalog, on a context detached from the caller's and capped at
// sessionCleanupTimeout, and never changes it. Any other error is returned
// as it is.
func (f *partitionedIndexFlow) withLockLostLeftovers(ctx context.Context, err, stepErr error) error {
	if !errors.Is(err, dbconn.ErrTableLockLost) {
		return err
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	leftovers, readErr := f.lockLostLeftovers(readCtx)
	return &PartitionedIndexLockLostError{Err: err, Step: stepErr, Leftovers: leftovers, ReadBack: readErr}
}

// lockLostLeftovers reads which of the build's indexes are still in place
// and invalid: the ON ONLY indexes not yet attached, by OID, and the failed
// leaf's index, when the build proved it its own, by its derived name on its
// partition. A valid index finished its build and is not a leftover. When
// the read fails, every candidate is returned with the error.
func (f *partitionedIndexFlow) lockLostLeftovers(ctx context.Context) ([]PartitionedIndexLeftover, error) {
	roots := f.openOnlyIndexes()
	leaf := f.ownFailedLeaf()
	var out []PartitionedIndexLeftover
	err := f.tx.read(ctx, "read back the indexes the build left when its lock was lost", func(ctx context.Context, q querier) error {
		out = nil
		for _, root := range roots {
			cur, found, err := relationByOID(ctx, q, root.oid)
			if err != nil {
				return err
			}
			if found && !cur.valid {
				out = append(out, onlyIndexLeftover(cur))
			}
		}
		if leaf == nil {
			return nil
		}
		cur, found, err := relationByName(ctx, q, leaf.node.schema, leaf.name)
		if err != nil {
			return err
		}
		if found && cur.relkind == "i" && cur.tableOID == leaf.node.oid && !cur.valid {
			out = append(out, leafIndexLeftover(cur))
		}
		return nil
	})
	if err == nil {
		return out, nil
	}
	out = nil
	for _, root := range roots {
		out = append(out, onlyIndexLeftover(root))
	}
	if leaf != nil {
		out = append(out, leafIndexLeftover(relationFacts{schema: leaf.node.schema, name: leaf.name, tableName: leaf.node.name}))
	}
	return out, err
}

// ownFailedLeaf is the leaf whose concurrent build failed, when the build
// proved the invalid index it left its own; nil otherwise.
func (f *partitionedIndexFlow) ownFailedLeaf() *failedLeafBuild {
	if f.failedLeaf == nil {
		return nil
	}
	invalid, ok := errors.AsType[*InvalidIndexError](f.failedLeaf.err)
	if !ok || !errors.Is(invalid.Cleanup, ErrBuildLeftInvalidIndex) {
		return nil
	}
	return f.failedLeaf
}

func onlyIndexLeftover(idx relationFacts) PartitionedIndexLeftover {
	return PartitionedIndexLeftover{
		Schema: idx.schema, Index: idx.name, Table: idx.tableName, OID: idx.oid, Partitioned: true,
		Drop: "DROP INDEX " + pgx.Identifier{idx.schema, idx.name}.Sanitize(),
	}
}

func leafIndexLeftover(idx relationFacts) PartitionedIndexLeftover {
	return PartitionedIndexLeftover{
		Schema: idx.schema, Index: idx.name, Table: idx.tableName, OID: idx.oid,
		Drop: "DROP INDEX CONCURRENTLY " + pgx.Identifier{idx.schema, idx.name}.Sanitize(),
	}
}

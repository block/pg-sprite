// This file is what a partitioned index build does when a partition's rows
// break the index (a data fault). A rerun meets the same rows until they are
// corrected, so the indexes the run created cannot become valid by being
// resumed. Left in place they still act: the parent's ON ONLY index is
// invalid but ready and, for a unique index, unique, and PostgreSQL gives
// every partition created or attached later a valid index cloned from it,
// so the tree enforces a constraint its declared schema does not have. The
// build therefore removes what it created and nothing depends on, and names
// what it leaves with the statement that removes it.

package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PartitionedIndexDataFaultError reports a partitioned index build that
// stopped because one leaf partition's rows break the index (SQLSTATE class
// 22 or 23), and what the build did with the indexes it had created. Its
// code is data-fault: the rows are what an operator corrects.
//
// The build drops the failed partition build's own invalid index, once it is
// proven that build's leftover, and each ON ONLY index the run created (the
// parent's, and a sub-partitioned partition's) that no partition index is
// attached to. Everything it created and could not drop is in Left, with the
// statement that removes it, and so is the parent's index when an earlier
// run created it.
type PartitionedIndexDataFaultError struct {
	// Schema and Table identify the leaf partition whose rows break the
	// index.
	Schema string
	Table  string
	// Index is the name of the index the build was building on that
	// partition.
	Index string
	// Err is the partition build's failure. Once the build's invalid index
	// on the partition is dropped it is the server's error; otherwise it is
	// the *InvalidIndexError that says what remains under the name.
	Err error
	// Dropped lists the indexes the build dropped after the fault, in drop
	// order.
	Dropped []PartitionedIndexLeftover
	// Left lists the indexes the build leaves in place after the fault,
	// each with why and with the statement that removes it.
	Left []PartitionedIndexLeftover
}

// PartitionedIndexLeftover is one index a partitioned index build that
// stopped on a data fault dropped or left.
type PartitionedIndexLeftover struct {
	// Schema and Index name the index; Table is the table it is on.
	Schema string
	Index  string
	Table  string
	// OID is the index's catalog identity.
	OID uint32
	// Partitioned is true for a partitioned table's ON ONLY index. While
	// one stands, PostgreSQL gives every partition created or attached under
	// its table later a valid index cloned from it, a unique one included.
	Partitioned bool
	// Drop is the statement that removes a left index; empty for one the
	// build dropped. On a partitioned table it is a plain DROP INDEX, which
	// takes ACCESS EXCLUSIVE on the table and every partition, and also
	// drops each partition index attached to it.
	Drop string
	// Cause is why the build left the index; nil for one it dropped.
	Cause error
}

// Error names the partition and what the build dropped and left.
func (e *PartitionedIndexDataFaultError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the rows of partition %s break index %s: %v",
		qualifiedName(e.Schema, e.Table), qualifiedName(e.Schema, e.Index), e.Err)
	for _, d := range e.Dropped {
		fmt.Fprintf(&b, "; dropped index %s (%d) on %s", qualifiedName(d.Schema, d.Index), d.OID, qualifiedName(d.Schema, d.Table))
	}
	for _, l := range e.Left {
		fmt.Fprintf(&b, "; left index %s (%d) on %s (%v), remove it with %s",
			qualifiedName(l.Schema, l.Index), l.OID, qualifiedName(l.Schema, l.Table), l.Cause, l.Drop)
	}
	return b.String()
}

// Unwrap returns the partition build's failure and why each index was
// left, so an invariant violation in the cleanup is found by errors.Is.
func (e *PartitionedIndexDataFaultError) Unwrap() []error {
	errs := []error{e.Err}
	for _, l := range e.Left {
		errs = append(errs, l.Cause)
	}
	return errs
}

// Code is data-fault, unless the build or its cleanup met an invariant
// violation, which outranks it as it does in OutcomeCode.
func (e *PartitionedIndexDataFaultError) Code() Code {
	if errors.Is(e, ErrInvariantViolation) {
		return CodeInvariantViolation
	}
	return CodeDataFault
}

// Why the build leaves an ON ONLY index after a data fault.
var (
	errOnlyIndexNotCreatedByRun = errors.New("an earlier run created it, and the build drops only what it created")
	errOnlyIndexInUse           = errors.New("a partition index is attached to it, or it is valid or attached under another index, so dropping it is not catalog-only")
	errOnlyIndexGone            = errors.New("it is no longer the index the build created")
	errLeafLeftoverStands       = errors.New("the recovery finished but the failed build's invalid index is still in the catalog")
)

// createdOnlyIndex is an ON ONLY index the run created, with the
// partitioned table it is on.
type createdOnlyIndex struct {
	index relationFacts
	table onlyIndexTable
}

// leafDataFault is the failure of a leaf partition's build that the rows
// broke. When the build's invalid index on the partition is proven its own
// leftover, it is dropped the way a rerun drops debris: proven abandoned
// under the partition's lock, quarantined by OID, dropped concurrently. An
// entry the build could not prove its own stays, and the *InvalidIndexError
// in Err says what it is.
func (f *partitionedIndexFlow) leafDataFault(ctx context.Context, node partitionNode, name, buildSQL string, buildErr error) *PartitionedIndexDataFaultError {
	fault := &PartitionedIndexDataFaultError{Schema: node.schema, Table: node.name, Index: name,
		Err: fmt.Errorf("build the index of partition %s: %w", node.qualified(), buildErr)}
	invalidErr, ok := errors.AsType[*InvalidIndexError](buildErr)
	if !ok || !errors.Is(invalidErr.Cleanup, ErrBuildLeftInvalidIndex) {
		return fault
	}
	leftover, found, err := f.readRelationByName(ctx, node.schema, name)
	if err != nil {
		fault.Left = append(fault.Left, leafLeftover(node, name, 0, err))
		return fault
	}
	if found {
		if err := f.dropLeafLeftover(ctx, buildSQL, leftover.oid); err != nil {
			fault.Left = append(fault.Left, leafLeftover(node, name, leftover.oid, err))
			return fault
		}
		f.changes++
		fault.Dropped = append(fault.Dropped, PartitionedIndexLeftover{Schema: node.schema, Index: name, Table: node.name, OID: leftover.oid})
	}
	// No invalid index remains under the name, so the failure is the
	// server's error alone.
	fault.Err = fmt.Errorf("build the index of partition %s: %w", node.qualified(), invalidErr.Build)
	return fault
}

// dropLeafLeftover removes the failed build's invalid index on a leaf
// partition with the recovery a rerun runs on debris, which proves it
// abandoned under the partition's lock before it drops it, then reads back
// that the entry oid is gone.
func (f *partitionedIndexFlow) dropLeafLeftover(ctx context.Context, buildSQL string, oid uint32) error {
	if _, err := recoverAbandonedIndex(ctx, f.pool, buildSQL, f.budget, recoveryPool{
		minConns: dropRecoveryMinConns,
		sessions: "recovery session and drop session",
	}, nil); err != nil {
		return err
	}
	return f.tx.read(ctx, "confirm the failed index is dropped", func(ctx context.Context, q querier) error {
		_, still, err := relationByOID(ctx, q, oid)
		if err != nil {
			return err
		}
		if still {
			return errLeafLeftoverStands
		}
		return nil
	})
}

// leafLeftover records the failed build's invalid index on a leaf
// partition, left after a drop that did not finish.
func leafLeftover(node partitionNode, name string, oid uint32, cause error) PartitionedIndexLeftover {
	return PartitionedIndexLeftover{Schema: node.schema, Index: name, Table: node.name, OID: oid,
		Drop: "DROP INDEX CONCURRENTLY " + pgx.Identifier{node.schema, name}.Sanitize(), Cause: cause}
}

// readRelationByName reads the relation that holds a name, in a brief
// read.
func (f *partitionedIndexFlow) readRelationByName(ctx context.Context, schema, name string) (relationFacts, bool, error) {
	var (
		rel   relationFacts
		found bool
	)
	err := f.tx.read(ctx, "read index "+qualifiedName(schema, name), func(ctx context.Context, q querier) error {
		var err error
		rel, found, err = relationByName(ctx, q, schema, name)
		return err
	})
	return rel, found, err
}

// leafBuildDataFault reports whether a leaf partition's build failed on the
// partition's rows, with or without an invalid index left under its name.
// An invariant violation is never a data fault.
func leafBuildDataFault(err error) bool {
	if errors.Is(err, ErrInvariantViolation) {
		return false
	}
	if invalidErr, ok := errors.AsType[*InvalidIndexError](err); ok {
		return invalidErr.buildDataFault()
	}
	return isDataFault(err) && !violatesCatalog(err)
}

// dropCreatedOnlyIndexes drops, after a data fault, each ON ONLY index the
// run created that no partition index is attached to, deepest first, and
// records each one it leaves. A parent index an earlier run created is left
// and named, since the build drops only what it created.
func (f *partitionedIndexFlow) dropCreatedOnlyIndexes(ctx context.Context, fault *PartitionedIndexDataFaultError) {
	for i := len(f.created) - 1; i >= 0; i-- {
		c := f.created[i]
		if err := f.dropUnattachedOnlyIndex(ctx, c); err != nil {
			fault.Left = append(fault.Left, onlyIndexLeftover(c, err))
			continue
		}
		f.changes++
		fault.Dropped = append(fault.Dropped, PartitionedIndexLeftover{
			Schema: c.index.schema, Index: c.index.name, Table: c.table.name, OID: c.index.oid, Partitioned: true,
		})
	}
	if f.parent.oid != 0 && !f.rep.ParentCreated {
		fault.Left = append(fault.Left, onlyIndexLeftover(createdOnlyIndex{index: f.parent, table: f.onlyTable()}, errOnlyIndexNotCreatedByRun))
	}
}

// onlyIndexLeftover records an ON ONLY index the build leaves, with the
// plain DROP INDEX that removes it.
func onlyIndexLeftover(c createdOnlyIndex, cause error) PartitionedIndexLeftover {
	return PartitionedIndexLeftover{
		Schema: c.index.schema, Index: c.index.name, Table: c.table.name, OID: c.index.oid, Partitioned: true,
		Drop: "DROP INDEX " + pgx.Identifier{c.index.schema, c.index.name}.Sanitize(), Cause: cause,
	}
}

// dropUnattachedOnlyIndex drops one ON ONLY index the run created, in one
// brief transaction under the pool's lock and statement budgets. A
// partitioned index has no concurrent drop: DROP INDEX takes ACCESS
// EXCLUSIVE on its table and on every partition of it, each wait bounded by
// lock_timeout (LK-2), and with no partition index attached it changes only
// the catalog. Under the table's lock the index is proved to be the one the
// run created, by OID, name, and table, still invalid, attached under no
// other index, and with no partition index attached to it; anything else
// is left. What the DROP INDEX removed is read back by OID before the
// commit.
func (f *partitionedIndexFlow) dropUnattachedOnlyIndex(ctx context.Context, c createdOnlyIndex) error {
	ref := pgx.Identifier{c.index.schema, c.index.name}
	return f.tx.run(ctx, "drop index "+qualifiedName(c.index.schema, c.index.name), catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := lockOnlyIndexTable(ctx, tx, c.table); err != nil {
				return err
			}
			// INV: ST-7 — the build drops only the index it created: the OID
			// it read back when it created it, still under that name on that
			// table.
			live, found, err := relationByOID(ctx, tx, c.index.oid)
			if err != nil {
				return err
			}
			if !found || live.schema != c.index.schema || live.name != c.index.name || live.tableOID != c.table.oid || !live.isPartitionedIndex() {
				return errOnlyIndexGone
			}
			attached, err := hasAttachedIndex(ctx, tx, c.index.oid)
			if err != nil {
				return err
			}
			if !onlyIndexDroppable(live, attached) {
				return errOnlyIndexInUse
			}
			if _, err := tx.Exec(ctx, "DROP INDEX "+ref.Sanitize()); err != nil {
				return err
			}
			_, still, err := relationByOID(ctx, tx, c.index.oid)
			if err != nil {
				return err
			}
			if still {
				return fmt.Errorf("%w: ST-7: index %s (%d) is still in the catalog after DROP INDEX %s, so the name resolved to another index; the drop was rolled back",
					ErrInvariantViolation, qualifiedName(c.index.schema, c.index.name), c.index.oid, ref.Sanitize())
			}
			return nil
		})
}

// onlyIndexDroppable reports whether dropping an ON ONLY index removes it
// alone, touching only the catalog: it is invalid, attached under no other
// partitioned index, and no partition index is attached to it.
func onlyIndexDroppable(live relationFacts, hasAttached bool) bool {
	if live.valid || live.isPartition {
		return false
	}
	return !hasAttached
}

// lockOnlyIndexTable locks the partitioned table an ON ONLY index is on in
// ACCESS EXCLUSIVE mode, the lock DROP INDEX takes on it, under the
// transaction's lock_timeout, and proves the name still answers to the
// table's identity. ONLY keeps the lock on the table itself; the DROP INDEX
// takes its partitions' locks when it runs.
func lockOnlyIndexTable(ctx context.Context, tx pgx.Tx, table onlyIndexTable) error {
	_, err := tx.Exec(ctx, "LOCK TABLE ONLY "+pgx.Identifier{table.schema, table.name}.Sanitize()+" IN ACCESS EXCLUSIVE MODE")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateUndefinedTable {
		return fmt.Errorf("%w: ST-7: %s no longer exists under that name", ErrInvariantViolation, table.qualified())
	}
	if err != nil {
		return err
	}
	var proven bool
	if err := tx.QueryRow(ctx, provePartitionedTableSQL, table.oid, table.schema, table.name).Scan(&proven); err != nil {
		return fmt.Errorf("prove table %s: %w", table.qualified(), err)
	}
	if !proven {
		return fmt.Errorf("%w: ST-7: %s is not the partitioned table (%d) the build resolved: it was renamed or replaced since",
			ErrInvariantViolation, table.qualified(), table.oid)
	}
	return nil
}

const hasAttachedIndexSQL = `SELECT EXISTS (
		   SELECT 1 FROM pg_catalog.pg_inherits h
		    WHERE h.inhparent OPERATOR(pg_catalog.=) $1)`

// hasAttachedIndex reports whether any index is attached to the
// partitioned index oid.
func hasAttachedIndex(ctx context.Context, q querier, oid uint32) (bool, error) {
	var attached bool
	if err := q.QueryRow(ctx, hasAttachedIndexSQL, oid).Scan(&attached); err != nil {
		return false, fmt.Errorf("read the indexes attached to index %d: %w", oid, err)
	}
	return attached, nil
}

// This file is the unwind of a partitioned unique index build that stopped
// on one partition's rows. The build leaves a valid prefix for every other
// stop, so a rerun resumes from it. A unique build stopped by its rows cannot
// keep that prefix: PostgreSQL gives every partition created or attached
// later a copy of each of the parent's indexes, built at once and valid, so
// the parent's invalid unique index would refuse, on every new partition,
// writes the schema still allows. The unwind removes what the build made: the
// parent's index, with the partition indexes attached to it, each
// sub-partitioned partition's index not yet attached, and the failed build's
// own invalid index on the partition. A rerun once the rows are corrected
// starts the build from the beginning.

package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// ErrPartitionedIndexUnwindUnproven is returned, inside a
// *PartitionedIndexUnwindError, when the unwind could not prove an index it
// would remove is still the one this build made or resumed: it was renamed,
// replaced, attached elsewhere, made valid, or given to a constraint, or the
// tree under it holds an index the build adopted from a partition rather
// than built. The unwind removes nothing it cannot prove its own, so the
// index stays and the error names it.
var ErrPartitionedIndexUnwindUnproven = errors.New("an index the stopped unique build would remove could not be proven to be the one it made")

// PartitionedIndexUnwindError is the partitioned index build's error when a
// unique build stopped because one partition's rows break the index, and
// the build then removed what it had made so no partition created later
// inherits the index. Fault is the partition build's failure, which holds
// the *InvalidIndexError whose code is CodeDataFault; OutcomeCode reports
// that code. Remaining names what is still in place: empty when the unwind
// removed everything, so a rerun starts the build from the beginning.
type PartitionedIndexUnwindError struct {
	// Fault is the partition build's failure.
	Fault error
	// Removed lists the indexes the unwind removed, in removal order,
	// schema-qualified with every identifier quoted. Removing the parent's
	// index removes the partition indexes attached to it, which are not
	// listed.
	Removed []string
	// Remaining lists, the same way, the indexes the build made that are
	// still in place: the parent's index and any sub-partitioned
	// partition's index when their removal failed, and the failed build's
	// invalid index when its removal failed or the build could not prove it
	// its own. Empty when the unwind removed everything.
	Remaining []string
	// Unwind is why an index remains; nil when Remaining is empty.
	Unwind error
}

// Error implements the error interface.
func (e *PartitionedIndexUnwindError) Error() string {
	if len(e.Remaining) == 0 {
		return fmt.Sprintf("%v; the unique build removed the indexes it had made (%s), so no partition created later inherits the index",
			e.Fault, strings.Join(e.Removed, ", "))
	}
	return fmt.Sprintf("%v; the unique build could not remove every index it had made, and %s remain, which a partition created later inherits as a valid unique index: %v",
		e.Fault, strings.Join(e.Remaining, ", "), e.Unwind)
}

// Unwrap exposes the fault and the unwind's failure to errors.Is and As, the
// fault first so its code is the outcome's.
func (e *PartitionedIndexUnwindError) Unwrap() []error {
	errs := []error{e.Fault}
	if e.Unwind != nil {
		errs = append(errs, e.Unwind)
	}
	return errs
}

// failedLeafBuild is the leaf partition whose concurrent build failed: what
// the unwind needs to remove that build's invalid index under the same proof
// a rerun's recovery would use.
type failedLeafBuild struct {
	node     partitionNode
	name     string
	buildSQL string
	err      error
}

// unwindUniqueDataFault returns err unchanged unless it is a unique build's
// leaf failing on its rows: an *InvalidIndexError coded CodeDataFault from
// the leaf build the flow recorded. Then it removes what the build made and
// returns the *PartitionedIndexUnwindError that says what was removed and
// what remains. Every other stop keeps its prefix for a rerun to resume.
func (f *partitionedIndexFlow) unwindUniqueDataFault(ctx context.Context, err error, lock *dbconn.TableLockSession) error {
	fault := f.uniqueDataFault(err)
	if fault == nil {
		return err
	}
	out := &PartitionedIndexUnwindError{Fault: err}
	var unwindErrs []error

	roots := append([]relationFacts{f.parent}, f.openSubIndexes...)
	var rootsErr error
	// unwindWithAttached keeps no root, so nothing is reported kept.
	out.Removed, _, out.Remaining, rootsErr = f.unwindRoots(ctx, roots, unwindWithAttached, lock)
	if rootsErr != nil {
		unwindErrs = append(unwindErrs, rootsErr)
	}

	leftover := pgx.Identifier{f.failedLeaf.node.schema, f.failedLeaf.name}.Sanitize()
	if remaining, leftoverErr := f.removeFailedLeftover(ctx, fault); leftoverErr != nil {
		unwindErrs = append(unwindErrs, leftoverErr)
		out.Remaining = append(out.Remaining, remaining)
	} else {
		out.Removed = append(out.Removed, leftover)
	}
	out.Unwind = errors.Join(unwindErrs...)
	return out
}

// uniqueDataFault returns the leaf's *InvalidIndexError when err is a unique
// build's leaf failing on its rows: coded CodeDataFault, from the leaf build
// the flow recorded, and carried by err. It returns nil for every other stop.
func (f *partitionedIndexFlow) uniqueDataFault(err error) *InvalidIndexError {
	if !f.req.unique || f.failedLeaf == nil {
		return nil
	}
	fault, ok := errors.AsType[*InvalidIndexError](f.failedLeaf.err)
	if !ok || fault.Code() != CodeDataFault || !errors.Is(err, fault) {
		return nil
	}
	return fault
}

// unwindScope says which roots removeUnwindRoots drops.
type unwindScope int

const (
	// unwindWithAttached drops each root with the partition indexes
	// attached under it, each proven to carry its derived name: the
	// unwind after a data fault, which removes the whole build.
	unwindWithAttached unwindScope = iota
	// unwindUnattachedOnly drops only the roots no index is attached
	// under, and leaves the others, whose partition indexes a rerun
	// resumes from: the cleanup after a caller's stop
	// (partitioned_index_cancel.go).
	unwindUnattachedOnly
)

// unwindRoots removes roots under scope and reads back, by identity, which
// are gone, returning their quoted names as removed, the roots
// unwindUnattachedOnly left on purpose because partition indexes are
// attached under them as kept, and the rest as remaining, with why any
// remain. What the transaction removed is read back rather than inferred
// from its error, so a COMMIT whose outcome is unknown names only what is
// still there.
func (f *partitionedIndexFlow) unwindRoots(ctx context.Context, roots []relationFacts, scope unwindScope, lock *dbconn.TableLockSession) (removed, kept, remaining []string, err error) {
	var errs []error
	keptOIDs, removeErr := f.removeUnwindRoots(ctx, roots, scope, lock)
	if removeErr != nil {
		errs = append(errs, removeErr)
	}
	present, readErr := f.presentRoots(ctx, roots)
	if readErr != nil {
		errs = append(errs, readErr)
	}
	for _, root := range roots {
		name := pgx.Identifier{root.schema, root.name}.Sanitize()
		switch {
		case readErr != nil:
			remaining = append(remaining, name)
		case !present[root.oid]:
			removed = append(removed, name)
		case slices.Contains(keptOIDs, root.oid):
			kept = append(kept, name)
		default:
			remaining = append(remaining, name)
		}
	}
	return removed, kept, remaining, errors.Join(errs...)
}

// removeUnwindRoots drops the parent's index and each sub-partitioned
// partition's unattached index in one transaction, so they go together or
// not at all. A partitioned index cannot be dropped concurrently, and its
// drop takes ACCESS EXCLUSIVE on its table and on every partition whose
// index is attached under it, so the tree is locked first, every wait
// bounded by the session's lock_timeout: the drop then never holds a
// partition's index while it waits for that partition, which would deadlock
// with any writer's statement. A deadlock with a writer's transaction that
// holds a partition and then writes through the parent stays possible; the
// server cancels one side, and a cancelled step committed nothing. The drop
// builds and scans nothing, so the locks are held for catalog work alone.
// Under unwindUnattachedOnly a root with an index attached under it is left
// in place and returned as kept, while the other roots are still dropped in
// the same transaction.
func (f *partitionedIndexFlow) removeUnwindRoots(ctx context.Context, roots []relationFacts, scope unwindScope, lock *dbconn.TableLockSession) ([]uint32, error) {
	table := qualifiedName(f.target.schema, f.target.table)
	var kept []uint32
	err := f.tx.run(ctx, "remove the indexes of the stopped unique build on "+table, catalogReadPath(), true, func(ctx context.Context, tx pgx.Tx) error {
		kept = nil
		// INV: LK-2 — the tree's ACCESS EXCLUSIVE locks are each bounded by
		// the transaction's lock_timeout, and the whole step by its
		// statement_timeout.
		if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{f.target.schema, f.target.table}.Sanitize()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateUndefinedTable {
				return fmt.Errorf("%w: partitioned table %s no longer exists under that name", ErrPartitionedIndexUnwindUnproven, table)
			}
			return err
		}
		current, found, err := relationByName(ctx, tx, f.target.schema, f.target.table)
		if err != nil {
			return err
		}
		if !found || current.oid != f.target.tableOID || current.relkind != "p" {
			return fmt.Errorf("%w: %s is no longer the partitioned table %d the build resolved",
				ErrPartitionedIndexUnwindUnproven, table, f.target.tableOID)
		}
		// INV: LK-1 — the lock session's keepalive reports a loss only
		// some time after it, so a drop that relies on the exclusion proves
		// it here, in its own transaction, under the tree's lock: the
		// table's advisory lock is held, in this database, by the lock's
		// own session. A nil lock is the online attach's index step, which
		// runs inside the attach's own lock and is not proven here.
		if lock != nil {
			if err := confirmLockInPoolDatabase(ctx, tx, lock, f.req.schema, f.req.table); err != nil {
				return fmt.Errorf("prove the table lock before dropping the indexes of %s: %w", table, err)
			}
		}
		var expectGone []uint32
		for _, root := range roots {
			// INV: LK-5 — each index is dropped only once it is proven, by
			// OID under the tree's lock, to be the one the build made or
			// resumed, with nothing adopted attached under it.
			descendants, err := f.proveUnwindRoot(ctx, tx, root, scope)
			if errors.Is(err, errUnwindRootInUse) {
				kept = append(kept, root.oid)
				continue
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DROP INDEX "+pgx.Identifier{root.schema, root.name}.Sanitize()); err != nil {
				return fmt.Errorf("drop index %s: %w", qualifiedName(root.schema, root.name), err)
			}
			expectGone = append(expectGone, root.oid)
			expectGone = append(expectGone, descendants...)
		}
		// INV: ST-7 — the drops name their indexes and the server resolves
		// the names, so the identities the proof covered must be gone
		// before the transaction commits; a name that resolved to another
		// index leaves its proven one in place, and the transaction rolls
		// back.
		var left int
		if err := tx.QueryRow(ctx, countRelationsSQL, expectGone).Scan(&left); err != nil {
			return fmt.Errorf("read back the drop of the indexes of %s: %w", table, err)
		}
		if left != 0 {
			return fmt.Errorf("%w: after the drop, %d of the indexes the unwind proved are still in the catalog, so a name resolved to another index",
				ErrPartitionedIndexUnwindUnproven, left)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return kept, nil
}

// errUnwindRootInUse marks a root the cleanup after a caller's stop leaves
// because partition indexes are attached under it: dropping it would drop
// them, and a rerun resumes from them.
var errUnwindRootInUse = errors.New("partition indexes are attached under it, so a rerun resumes from it")

const countRelationsSQL = `SELECT pg_catalog.count(*) FROM pg_catalog.pg_class c
		  WHERE c.oid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])`

// proveUnwindRoot proves, under the tree's lock, that root is still the
// partitioned index the build made or resumed: the same identity under the
// same name, on the same table, with the definition it was checked with,
// invalid, attached to nothing, and backing no constraint. It returns the
// indexes attached under it, at every depth, once each is proven to carry the
// name the build derives for its partition: an index under any other name
// is one the build adopted from a partition, and dropping the parent's index
// would drop it with it. Under unwindUnattachedOnly a root with any index
// attached under it, or a valid root, whose build finished, is refused with
// errUnwindRootInUse, which removeUnwindRoots leaves in place.
func (f *partitionedIndexFlow) proveUnwindRoot(ctx context.Context, q querier, root relationFacts, scope unwindScope) ([]uint32, error) {
	name := qualifiedName(root.schema, root.name)
	cur, found, err := relationByOID(ctx, q, root.oid)
	if err != nil {
		return nil, err
	}
	switch {
	case !found:
		return nil, fmt.Errorf("%w: index %s (%d) is no longer in the catalog", ErrPartitionedIndexUnwindUnproven, name, root.oid)
	case cur.schema != root.schema || cur.name != root.name:
		return nil, fmt.Errorf("%w: index %d is now named %s, not %s", ErrPartitionedIndexUnwindUnproven,
			root.oid, qualifiedName(cur.schema, cur.name), name)
	case !cur.isPartitionedIndex() || cur.tableOID != root.tableOID:
		return nil, fmt.Errorf("%w: %s is %s, not the partitioned index the build made", ErrPartitionedIndexUnwindUnproven, name, describeRelation(cur))
	case cur.def != root.def:
		return nil, fmt.Errorf("%w: %s no longer has the definition the build checked", ErrPartitionedIndexUnwindUnproven, name)
	case cur.isPartition:
		return nil, fmt.Errorf("%w: %s is attached to another partitioned index", ErrPartitionedIndexUnwindUnproven, name)
	case cur.backsConstraint:
		return nil, fmt.Errorf("%w: %s backs a constraint", ErrPartitionedIndexUnwindUnproven, name)
	case cur.valid && scope == unwindUnattachedOnly:
		// The build finished before the stop reached the cleanup: every
		// partition has its index attached, so the root is kept as any root
		// with an index under it is, and nothing is named to drop.
		return nil, fmt.Errorf("index %s stays: it is valid, so the build finished: %w", name, errUnwindRootInUse)
	case cur.valid:
		return nil, fmt.Errorf("%w: %s is valid, so every partition under it has an index attached", ErrPartitionedIndexUnwindUnproven, name)
	}
	attached, err := attachedDescendants(ctx, q, root.oid)
	if err != nil {
		return nil, err
	}
	if scope == unwindUnattachedOnly && len(attached) > 0 {
		return nil, fmt.Errorf("index %s stays: %w", name, errUnwindRootInUse)
	}
	oids := make([]uint32, 0, len(attached))
	for _, a := range attached {
		if a.name != derivedPartitionIndexName(f.req.index, a.tableOID) {
			return nil, fmt.Errorf("%w: index %s is attached under %s and was adopted from its partition, not built, so dropping %s would drop it too",
				ErrPartitionedIndexUnwindUnproven, qualifiedName(a.schema, a.name), name, name)
		}
		oids = append(oids, a.oid)
	}
	return oids, nil
}

// descendantIndex is one index attached under a partitioned index, at any
// depth.
type descendantIndex struct {
	oid      uint32
	schema   string
	name     string
	tableOID uint32
}

// attachedDescendantsSQL lists the indexes attached under index $1 at every
// depth. pg_inherits holds no cycle, so the recursion ends at the leaves.
const attachedDescendantsSQL = `WITH RECURSIVE d(oid) AS (
		     SELECT h.inhrelid FROM pg_catalog.pg_inherits h
		      WHERE h.inhparent OPERATOR(pg_catalog.=) $1
		     UNION ALL
		     SELECT h.inhrelid FROM pg_catalog.pg_inherits h
		       JOIN d ON h.inhparent OPERATOR(pg_catalog.=) d.oid)
		 SELECT c.oid, n.nspname::pg_catalog.text, c.relname::pg_catalog.text, i.indrelid
		   FROM d
		   JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.oid
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		   JOIN pg_catalog.pg_index i ON i.indexrelid OPERATOR(pg_catalog.=) c.oid
		  ORDER BY c.oid`

func attachedDescendants(ctx context.Context, q querier, indexOID uint32) ([]descendantIndex, error) {
	rows, err := q.Query(ctx, attachedDescendantsSQL, indexOID)
	if err != nil {
		return nil, fmt.Errorf("list the indexes attached under index %d: %w", indexOID, err)
	}
	defer rows.Close()
	var out []descendantIndex
	for rows.Next() {
		var a descendantIndex
		if err := rows.Scan(&a.oid, &a.schema, &a.name, &a.tableOID); err != nil {
			return nil, fmt.Errorf("scan the indexes attached under index %d: %w", indexOID, err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the indexes attached under index %d: %w", indexOID, err)
	}
	return out, nil
}

// presentRoots reads which of the roots are still in the catalog, by
// identity.
func (f *partitionedIndexFlow) presentRoots(ctx context.Context, roots []relationFacts) (map[uint32]bool, error) {
	present := map[uint32]bool{}
	err := f.tx.read(ctx, "read back the indexes of the stopped unique build", func(ctx context.Context, q querier) error {
		for _, root := range roots {
			_, found, err := relationByOID(ctx, q, root.oid)
			if err != nil {
				return err
			}
			present[root.oid] = found
		}
		return nil
	})
	return present, err
}

// removeFailedLeftover removes the failed build's invalid index on its
// partition when the build proved it its own (ErrBuildLeftInvalidIndex), with
// the proof a rerun's recovery uses: under the partition's SHARE UPDATE
// EXCLUSIVE lock, bounded, it is re-verified by identity, renamed to a name
// derived from its OID, and dropped concurrently under the build's budget. A
// leftover the build could not prove its own is left for an operator. Either
// way the name must be free afterwards, which is read back. On a failure it
// also returns the quoted name the index is left under: the recovery renames
// it before the drop, so one whose drop was cut short is read back by OID
// (settleFailedLeftover).
func (f *partitionedIndexFlow) removeFailedLeftover(ctx context.Context, fault *InvalidIndexError) (string, error) {
	leaf := f.failedLeaf
	name := qualifiedName(leaf.node.schema, leaf.name)
	ref := pgx.Identifier{leaf.node.schema, leaf.name}.Sanitize()
	if !errors.Is(fault.Cleanup, ErrBuildLeftInvalidIndex) {
		return ref, fmt.Errorf("%w: the failed build's index %s on partition %s could not be proven its own: %w",
			ErrPartitionedIndexUnwindUnproven, name, leaf.node.qualified(), fault.Cleanup)
	}
	var leafOID uint32
	if err := f.tx.read(ctx, "read the invalid index "+name, func(ctx context.Context, q querier) error {
		occupant, found, err := relationByName(ctx, q, leaf.node.schema, leaf.name)
		if found && occupant.tableOID == leaf.node.oid {
			leafOID = occupant.oid
		}
		return err
	}); err != nil {
		return ref, err
	}
	if _, err := recoverAbandonedIndex(ctx, f.pool, leaf.buildSQL, f.budget, recoveryPool{
		minConns: dropRecoveryMinConns,
		sessions: "recovery session and drop session",
	}, nil); err != nil {
		return f.settleFailedLeftover(ctx, leafOID, ref,
			fmt.Errorf("remove the invalid index %s on partition %s: %w", name, leaf.node.qualified(), err))
	}
	return ref, f.tx.read(ctx, "read back the removal of index "+name, func(ctx context.Context, q querier) error {
		occupant, found, err := relationByName(ctx, q, leaf.node.schema, leaf.name)
		if err != nil {
			return err
		}
		if found {
			return fmt.Errorf("%w: after the removal, %s is held by %s", ErrPartitionedIndexUnwindUnproven, name, describeRelation(occupant))
		}
		return nil
	})
}

// settleFailedLeftover says what a removal of the failed build's invalid
// index that did not finish left, and makes sure nothing of it still runs.
// When the cleanup's cap ended the removal's DROP INDEX CONCURRENTLY, the
// client returned without waiting for the server, so the drop's backend is
// cancelled and awaited here. The recovery renames the index before it
// drops it, so the index is read back by its OID and named as it is now,
// with the DROP INDEX CONCURRENTLY that removes it; a rerun once the rows
// are corrected recovers it as debris. The read-back keeps
// settleReadBackReserve of the step for itself, so it names the index
// whether or not the stop finished in time. An index that is gone was
// removed after all, and an index never read by OID keeps the name it was
// built under, which is still its own: the recovery had not reached it.
//
// INV: LK-2 — this is one bounded step after the cap: it runs detached from
// the ended context, capped at sessionCleanupTimeout, on pooled sessions
// outside any transaction, so no rollback follows it. A cleanup that the
// cap cut short in this removal therefore returns at most
// 2 × sessionCleanupTimeout after the stop, as cleanupContext states.
func (f *partitionedIndexFlow) settleFailedLeftover(ctx context.Context, oid uint32, ref string, removeErr error) (string, error) {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	errs := []error{removeErr}
	if interrupted, ok := errors.AsType[*concurrentDropInterruptedError](removeErr); ok {
		if err := f.stopInterruptedDropWithin(settle, interrupted); err != nil {
			errs = append(errs, err)
		}
	}
	if oid == 0 {
		return ref, leftoverError(ref, ref, errs)
	}
	facts, found, err := relationByOID(settle, f.pool, oid)
	if err != nil {
		stays := ref + ", or in the same schema as " + quarantineName(oid) + " if the recovery renamed it"
		return ref, leftoverError(stays, ref, append(errs, err))
	}
	if !found {
		// The drop finished before the cancel reached it.
		return ref, nil
	}
	current := pgx.Identifier{facts.schema, facts.name}.Sanitize()
	stays := current
	if current != ref {
		stays = current + " (the recovery renamed it, so " + ref + " no longer exists)"
	}
	return current, leftoverError(stays, current, errs)
}

// settleReadBackReserve is the part of settleFailedLeftover's step kept for
// reading the index back by OID after the interrupted drop's stop.
const settleReadBackReserve = time.Second

// stopInterruptedDropWithin stops drop's backend on a pooled session,
// leaving settleReadBackReserve of ctx for the read-back that follows.
func (f *partitionedIndexFlow) stopInterruptedDropWithin(ctx context.Context, drop *concurrentDropInterruptedError) error {
	stop, cancel := context.WithTimeout(ctx, sessionCleanupTimeout-settleReadBackReserve)
	defer cancel()
	conn, err := f.pool.Acquire(stop)
	if err != nil {
		return fmt.Errorf("acquire a session to stop the interrupted drop on backend %d: %w", drop.pid, err)
	}
	defer conn.Release()
	return stopInterruptedDrop(stop, conn, drop)
}

// leftoverError is why the failed build's invalid index stays, as stays
// describes it, with the statement that removes it under drop.
func leftoverError(stays, drop string, errs []error) error {
	return fmt.Errorf("%w; the invalid index stays as %s: remove it with DROP INDEX CONCURRENTLY %s, or correct the rows and run the same statement again, which recovers it",
		errors.Join(errs...), stays, drop)
}

// stopInterruptedDrop cancels the backend of a DROP INDEX CONCURRENTLY whose
// client gave up, while that backend still runs the drop, and waits until it
// provably stopped, within ctx. The cancel names the backend by its pid and
// the statement it runs, so a pid the server has since given to another
// session is never cancelled.
func stopInterruptedDrop(ctx context.Context, conn *pgxpool.Conn, drop *concurrentDropInterruptedError) error {
	if _, err := conn.Exec(ctx, `
		SELECT pg_catalog.pg_cancel_backend(a.pid)
		  FROM pg_catalog.pg_stat_activity a
		 WHERE a.pid OPERATOR(pg_catalog.=) $1
		   AND a.query OPERATOR(pg_catalog.=) $2
		   AND a.state OPERATOR(pg_catalog.=) 'active'`, int64(drop.pid), drop.sql); err != nil {
		return fmt.Errorf("cancel the interrupted drop on backend %d: %w", drop.pid, err)
	}
	if err := awaitBackendStopped(ctx, conn, drop.pid); err != nil {
		return fmt.Errorf("the interrupted drop on backend %d: %w", drop.pid, err)
	}
	return nil
}

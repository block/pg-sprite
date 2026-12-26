// This file is the proven drop of an unfinished partitioned index build's
// leftover: the invalid index a partitioned index build (partitioned_index.go)
// leaves on the parent when it stops before every partition has its index
// attached. PostgreSQL clones every index of a partitioned table, valid or
// not, onto a partition created or attached later, as a valid index, so a
// leftover unique index rejects writes on every new partition that the schema
// no longer asks for. A desired file that no longer declares the index removes
// it here, once nothing is still building it.

package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// DropUnfinishedPartitionedIndex drops the invalid index of the partitioned
// table schema.table that a partitioned index build left unfinished, with
// the plain DROP INDEX, the only drop PostgreSQL has for a partitioned
// index. definition is the one the plan carried for it
// (schemadiff.DroppedObject.Definition); the caller has admitted the drop
// as destructive. It drops nothing unless it first proves no build of the
// index is still running:
//
//  1. it takes the table's advisory lock (LK-1), the one every partitioned
//     build holds for its whole run, without waiting: a lock another
//     session holds refuses the drop with a *dbconn.TableLockHeldError
//     naming the holder, since a build between two partitions holds nothing
//     else;
//  2. under that lock it reads pg_stat_progress_create_index, and refuses
//     with an *InvalidIndexError carrying ErrInvalidIndexBuildInFlight when
//     a backend is building an index on the table or any partition, before
//     it queues for a lock that build holds;
//  3. in one engine-owned transaction under b's lock_timeout and
//     statement_timeout, it takes ACCESS EXCLUSIVE on the table, which
//     reaches every partition and so waits out any build the progress view
//     hid from this role, and reads the index again: it must still be the
//     partitioned index of schema.table, not attached under another index,
//     with the planned definition, and, read by that OID, still invalid
//     (ErrDroppedIndexDrift otherwise); a replica identity index is refused
//     with ErrUnsupportedAcceptedBlocking.
//
// The DROP INDEX then removes the parent's index and every partition index
// attached under it, and the transaction reads back that none of them is
// left before it commits. The table's lock is held for the catalog change
// only: an index drop reads no rows. An exhausted lock budget is a
// *BudgetError with CauseLock and nothing was submitted; a statement-budget
// cancellation is a *BudgetError with CauseStatement and any other server
// error a *BlockingExecutionError, both rolled back; and a commit the client
// cannot confirm is a *BlockingOutcomeUnknownError. cfg is the connection
// target the advisory lock's dedicated session dials, the same Config the
// pool was made from.
func DropUnfinishedPartitionedIndex(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, schema, table, index, definition string, b BlockingBudget) (BlockingIndexDrop, error) {
	if err := b.Validate(); err != nil {
		return BlockingIndexDrop{}, err
	}
	if schema == "" || table == "" || index == "" {
		return BlockingIndexDrop{}, fmt.Errorf("%w: a drop needs the schema, table, and index names, got %q, %q, %q",
			ErrUnqualifiedTable, schema, table, index)
	}
	if definition == "" {
		return BlockingIndexDrop{}, fmt.Errorf("%w: dropping index %s.%s needs the definition the plan carried for it",
			ErrInvariantViolation, schema, index)
	}
	var rep BlockingIndexDrop
	// INV: LK-5 — the advisory lock every partitioned build holds for its
	// whole run excludes a pg-sprite build between two partitions, when it
	// holds no table lock at all.
	err := runUnderParentLock(ctx, cfg, pool, schema, table, "the drop of an unfinished partitioned index build", func(lockedCtx context.Context) error {
		if err := refuseIndexBuildOnTree(lockedCtx, pool, schema, table, index); err != nil {
			return err
		}
		var dropErr error
		rep, dropErr = dropUnfinishedPartitionedIndex(lockedCtx, pool, schema, table, index, definition, b, progress.WallClock{})
		return dropErr
	})
	if err != nil {
		return BlockingIndexDrop{}, err
	}
	return rep, nil
}

// dropUnfinishedPartitionedIndex is the drop's one transaction, run under the
// table's advisory lock.
func dropUnfinishedPartitionedIndex(ctx context.Context, pool *pgxpool.Pool, schema, table, index, definition string,
	b BlockingBudget, clock progress.Clock) (BlockingIndexDrop, error) {
	ref := pgx.Identifier{schema, index}
	tableRef := pgx.Identifier{schema, table}
	rep := BlockingIndexDrop{Schema: schema, Table: table, Index: index}

	start := clock.Now()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return BlockingIndexDrop{}, fmt.Errorf("begin the drop of %s: %w", ref.Sanitize(), err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller,
		// and the tree's ACCESS EXCLUSIVE lock on a live session, past its
		// stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()

	// INV: LK-2 — the transaction-local budgets override every session
	// default on the session that drops the index.
	settings := "SET LOCAL lock_timeout = " + strconv.FormatInt(b.LockTimeout.Milliseconds(), 10) +
		"; SET LOCAL statement_timeout = " + strconv.FormatInt(b.StatementTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, settings); err != nil {
		return BlockingIndexDrop{}, fmt.Errorf("set the drop budgets: %w", err)
	}
	// INV: LK-2 — a commit that would wait for a missing synchronous standby
	// is refused before the lock: no server timeout ends the commit's wait,
	// and the lock would block the table's reads meanwhile.
	if err := RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return BlockingIndexDrop{}, err
	}
	// The index is read under the search_path the plan's definition was read
	// under, the schema then public, so an expression's function or an
	// operator class in the schema prints alike in both reads.
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(schema, "public")); err != nil {
		return BlockingIndexDrop{}, fmt.Errorf("set the drop search_path: %w", err)
	}
	// INV: LK-2 — the parent's lock, which recurses to every partition, is
	// requested under lock_timeout before anything is submitted, so an
	// exhausted lock budget drops nothing. A concurrent build holds its
	// partition's SHARE UPDATE EXCLUSIVE lock until it ends, so once this
	// lock is granted no index build runs anywhere in the tree.
	if _, err := tx.Exec(ctx, "LOCK TABLE "+tableRef.Sanitize()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return BlockingIndexDrop{}, acceptedBlockingLockError(ctx, err, b)
	}
	oid, err := readPartitionedIndexToDrop(ctx, tx, schema, table, index, definition)
	if err != nil {
		return BlockingIndexDrop{}, err
	}
	// INV: LK-5 — the entry dropped is the one proven unfinished: read by
	// the OID just verified, under the lock that excludes every builder in
	// the tree and keeps a partition's attach from validating it before the
	// drop.
	if err := refuseValidPartitionedIndex(ctx, tx, ref, oid); err != nil {
		return BlockingIndexDrop{}, err
	}
	if err := refuseReplicaIdentityDrop(ctx, tx, statement.IndexRelation{Schema: schema, Name: index, Kind: statement.IndexRelationIndex}); err != nil {
		return BlockingIndexDrop{}, err
	}
	partitionOIDs, partitionNames, err := attachedPartitionIndexes(ctx, tx, oid)
	if err != nil {
		return BlockingIndexDrop{}, err
	}

	if _, err := tx.Exec(ctx, PartitionedIndexDropSQL(schema, index)); err != nil {
		return BlockingIndexDrop{}, acceptedBlockingStatementError(ctx, err, b)
	}
	if err := confirmIndexesDropped(ctx, tx, ref, oid, partitionOIDs); err != nil {
		return BlockingIndexDrop{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BlockingIndexDrop{}, &BlockingOutcomeUnknownError{Err: err}
	}
	rep.IndexOID = oid
	rep.PartitionIndexes = partitionNames
	rep.Duration = clock.Now().Sub(start)
	return rep, nil
}

// refuseValidPartitionedIndex refuses, with ErrDroppedIndexDrift, the drop of
// the partitioned index oid once it is valid: a build attached the last
// partition's index after the plan was derived, so the index is no longer an
// unfinished build's leftover, and a plan derived now drops it as the
// blocking drop of a complete index.
func refuseValidPartitionedIndex(ctx context.Context, tx pgx.Tx, ref pgx.Identifier, oid uint32) error {
	var valid bool
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT i.indisvalid
		  FROM pg_catalog.pg_index i
		 WHERE i.indexrelid OPERATOR(pg_catalog.=) $1::pg_catalog.oid`, oid).Scan(&valid)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: index %s (oid %d) is gone; re-plan", ErrDroppedIndexDrift, ref.Sanitize(), oid)
	case err != nil:
		return fmt.Errorf("read whether index %s is valid before dropping it: %w", ref.Sanitize(), err)
	case valid:
		return fmt.Errorf("%w: index %s is valid now, so a build finished it after the plan was derived and it is no longer an unfinished build's leftover; nothing was dropped; re-plan",
			ErrDroppedIndexDrift, ref.Sanitize())
	}
	return nil
}

// refuseIndexBuildOnTree refuses the drop of index, with an *InvalidIndexError
// carrying ErrInvalidIndexBuildInFlight, while pg_stat_progress_create_index
// shows a backend building an index on the partitioned table schema.table or
// on any partition in its tree: a build not run under the table's advisory
// lock, such as one an operator started by hand. It runs before the drop's
// table lock is requested, so the drop does not queue behind that build's
// lock and block the tree's writes while it waits. A build this role cannot
// see is waited out by the table lock instead, under its lock_timeout.
func refuseIndexBuildOnTree(ctx context.Context, q querier, schema, table, index string) error {
	var builder *int32
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := q.QueryRow(ctx, `
		SELECT (SELECT p.pid
		          FROM pg_catalog.pg_stat_progress_create_index p
		         WHERE p.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
		           AND p.relid OPERATOR(pg_catalog.=) ANY (
		                 SELECT tree.relid FROM pg_catalog.pg_partition_tree(t.oid::pg_catalog.regclass) tree)
		         ORDER BY p.pid
		         LIMIT 1)
		  FROM pg_catalog.pg_class t
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) t.relnamespace
		 WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND t.relname OPERATOR(pg_catalog.=) $2
		   AND t.relkind OPERATOR(pg_catalog.=) 'p'`, schema, table).Scan(&builder)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: %s is no longer a partitioned table; re-plan", ErrDroppedIndexDrift, pgx.Identifier{schema, table}.Sanitize())
	case err != nil:
		return fmt.Errorf("read the index builds on %s and its partitions: %w", pgx.Identifier{schema, table}.Sanitize(), err)
	}
	pid := pidValue(builder)
	if pid == 0 {
		return nil
	}
	return &InvalidIndexError{
		Schema: schema, Index: index, Table: table, BuilderPID: pid,
		Cleanup: fmt.Errorf("%w: backend %d is building an index on %s or one of its partitions, so the unfinished partitioned index is not dropped while it runs",
			ErrInvalidIndexBuildInFlight, pid, pgx.Identifier{schema, table}.Sanitize()),
	}
}

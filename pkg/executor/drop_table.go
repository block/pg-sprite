package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// ErrDroppedTableHasParent means a reviewed table drop names a partition or
// an inheritance child, read under the table's lock. Its rows are also
// rows of the table above it, so dropping it changes what that table holds,
// which the plan did not review. Nothing was dropped. ExecutePurgeQuarantine
// refuses with it a quarantined table attached to another table since the
// quarantine. The outcome is permanent.
var ErrDroppedTableHasParent = errors.New("the table the plan drops is a partition or an inheritance child")

// ErrDroppedTableHasDependents means PostgreSQL refused the reviewed table
// drop because another object depends on the table, such as a view or a
// foreign key of another table. The drop never says CASCADE, so the
// server refuses rather than remove objects the plan did not review.
// Nothing was dropped. The outcome is permanent until the dependent
// objects are removed or changed.
var ErrDroppedTableHasDependents = errors.New("other objects depend on the table the plan drops")

// sqlstateDependentObjectsStillExist is the server's refusal of a drop
// without CASCADE that other objects depend on.
const sqlstateDependentObjectsStillExist = "2BP01"

// sqlstateInvalidSchemaName is the server's refusal of a name in a schema
// that does not exist.
const sqlstateInvalidSchemaName = "3F000"

// sqlstateWrongObjectType is the server's refusal of a statement on a
// relation of the wrong kind, such as LOCK TABLE on a sequence.
const sqlstateWrongObjectType = "42809"

// ExecuteDropTable drops one reviewed table with DROP TABLE, without
// CASCADE, in a single transaction under the budget b, retrying a lock
// timeout under retry. A caller has already admitted the drop as
// destructive; definition is the one its plan recorded with
// schemadiff.DroppedTableDefinition.
//
// Each attempt takes the table's ACCESS EXCLUSIVE lock, which the drop
// takes anyway, before reading anything, and holds it until the drop
// commits, so the table cannot change between the check and the drop. Under
// the lock it reads the table again and refuses, dropping nothing:
//
//   - when the table no longer exists (ErrTableNotFound);
//   - when its definition differs from the reviewed one, or the name now
//     stands for another kind of relation (ErrDroppedObjectDrift);
//   - when it is a partitioned table or has inheritance children, which
//     the drop would remove too (ErrDroppedObjectHasDescendants);
//   - when it is a partition or an inheritance child
//     (ErrDroppedTableHasParent).
//
// A view, another table's foreign key, or any other object that depends on
// the table makes the server refuse the drop (ErrDroppedTableHasDependents).
// A COMMIT that does not return success reports *CommitOutcomeUnknownError:
// the table may be gone, so the caller inspects the catalog before retrying.
func ExecuteDropTable(ctx context.Context, pool *pgxpool.Pool, schema, table, definition string, b Budget, retry RetryPolicy) error {
	return executeDropTable(ctx, pool, schema, table, definition, b, retry, nil, dropTableStatement())
}

// ExecuteDropTableWithProgress runs ExecuteDropTable, with the same checks
// and the same refusals, while updating tracker as one optimistic step.
// While a reader or writer holds the table, progress names the holder the
// drop waits for outside the lock queue, and each bounded attempt is
// counted. The caller may poll tracker concurrently with this blocking
// call. Cancelling ctx during the wait ends the step before it requests
// the table's lock, so nothing is dropped.
func ExecuteDropTableWithProgress(ctx context.Context, pool *pgxpool.Pool, schema, table, definition string, b Budget, retry RetryPolicy, tracker *progress.Tracker) (err error) {
	if tracker == nil {
		return fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	tracker.Start(1, progress.OperationOptimistic)
	tracker.StartStep(1, progress.OperationOptimistic, "DROP TABLE "+pgx.Identifier{schema, table}.Sanitize())
	defer func() { tracker.Finish(err) }()
	return executeDropTable(ctx, pool, schema, table, definition, b, retry, tracker, dropTableStatement())
}

// removeTable is the statement a table drop attempt ends with, run under
// the table's lock once the table is proven to be the reviewed one:
// DROP TABLE for ExecuteDropTable, the move into a quarantine schema for
// ExecuteQuarantineTable. run is the statement, given the table's
// sanitized qualified name; outcome is what it does to the table, which
// every refusal of the attempt names as not done.
type removeTable struct {
	outcome removal
	run     func(ctx context.Context, tx pgx.Tx, target string, b Budget) error
}

// removal is what a table drop attempt does to the table, as its
// refusals word it: "nothing was dropped" or "nothing was moved".
type removal string

const (
	tableDropped removal = "dropped"
	tableMoved   removal = "moved"
)

// nothing is the clause a refusal of an attempt ends with.
func (r removal) nothing() string { return "nothing was " + string(r) }

// likeTheDrop is the clause a refusal of a table in a hierarchy ends with.
// Its cause names what dropping the table would do, which is what the plan
// reviewed; a quarantine stands in for that drop, so it says it refuses
// what the drop refuses before saying the table was not moved.
func (r removal) likeTheDrop() string {
	if r == tableMoved {
		return "the quarantine stands in for that drop, so it refuses it too; " + r.nothing()
	}
	return r.nothing()
}

// dropTableStatement drops target without CASCADE.
func dropTableStatement() removeTable {
	return removeTable{outcome: tableDropped, run: func(ctx context.Context, tx pgx.Tx, target string, b Budget) error {
		if _, err := tx.Exec(ctx, "DROP TABLE "+target); err != nil {
			return dropTableError(err, b, tableDropped, "DROP TABLE "+target)
		}
		return nil
	}}
}

// executeDropTable is ExecuteDropTable, reporting the wait outside the lock
// queue and each bounded attempt to tracker when one is set, and ending
// each attempt with remove.
func executeDropTable(ctx context.Context, pool *pgxpool.Pool, schema, table, definition string, b Budget, retry RetryPolicy, tracker *progress.Tracker, remove removeTable) error {
	if err := b.validate(); err != nil {
		return fmt.Errorf("drop table: %w", err)
	}
	if err := retry.validate(); err != nil {
		return fmt.Errorf("drop table: %w", err)
	}
	if schema == "" || table == "" {
		return fmt.Errorf("%w: a table drop needs a schema and a table, got %q.%q", ErrInvariantViolation, schema, table)
	}
	if definition == "" {
		return fmt.Errorf("%w: a table drop needs the definition its plan reviewed", ErrInvariantViolation)
	}
	// INV: LK-2 — the drop takes ACCESS EXCLUSIVE on the table and its
	// descendants, so it requests the lock once no long-lived reader or
	// writer holds one there, and ends without requesting it when one is
	// still there after HolderWait.
	held := []lockedTable{{schema: schema, table: table, descendants: true, modes: readAndWriteLockModes()}}
	if err := awaitLockQueue(ctx, pool, held, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return fmt.Errorf("drop table: %w", err)
	}
	return executeWithLockRetryObserved(ctx, retry, func(ctx context.Context) error {
		return dropTableAttempt(ctx, pool, schema, table, definition, b, remove)
	}, sleepContext, func(attempt int) {
		if tracker != nil {
			tracker.SetAttempt(attempt)
		}
	})
}

// dropTableAttempt is one bounded attempt of ExecuteDropTable, or of
// ExecuteQuarantineTable, ending with remove.
func dropTableAttempt(ctx context.Context, pool *pgxpool.Pool, schema, table, definition string, b Budget, remove removeTable) error {
	return exclusiveTableAttempt(ctx, pool, schema, table, b, remove.outcome, func(ctx context.Context, tx pgx.Tx, target string) error {
		if err := refuseDroppedTableDrift(ctx, tx, schema, table, definition, target, b, remove.outcome); err != nil {
			return err
		}
		return remove.run(ctx, tx, target, b)
	})
}

// exclusiveTableAttempt is one bounded transaction on the table
// schema.table: under the budget b it takes the table's ACCESS EXCLUSIVE
// lock, runs body under it, and commits. body receives the table's
// sanitized qualified name. outcome is what body does to the table, which
// every refusal before body names as not done. The table drop, the
// quarantine, the restore of a quarantined table, and the purge of a
// quarantine each run one.
func exclusiveTableAttempt(ctx context.Context, pool *pgxpool.Pool, schema, table string, b Budget, outcome removal, body func(ctx context.Context, tx pgx.Tx, target string) error) error {
	target := pgx.Identifier{schema, table}.Sanitize()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin the transaction on %s: %w", target, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way. It runs detached and
		// bounded so a cancelled attempt still releases the table's lock and
		// a wedged socket cannot hold the attempt open.
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	// INV: LK-2 — the lock wait, the checks, and body all run under the
	// caller's transaction-local budgets.
	setBudgets := "SET LOCAL lock_timeout = " + strconv.FormatInt(b.LockTimeout.Milliseconds(), 10) +
		"; SET LOCAL statement_timeout = " + strconv.FormatInt(b.StatementTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, setBudgets); err != nil {
		return fmt.Errorf("set the budgets of the transaction on %s: %w", target, err)
	}
	// INV: LK-2 — a commit that would wait for a missing synchronous
	// standby is refused before the lock: no server timeout ends the commit's
	// wait, a cancel ends it only once the commit already stands, and the
	// lock would block the table's reads meanwhile.
	if err := RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return err
	}
	if err := refuseNonTableBeforeLock(ctx, tx, schema, table, target, b, outcome); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE ONLY "+target+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateWrongObjectType {
			// The name now stands for a relation LOCK TABLE refuses, such
			// as a sequence or a materialized view: not the reviewed table.
			return fmt.Errorf("%w: %s is no longer a table; %s; re-plan: %w", ErrDroppedObjectDrift, target, outcome.nothing(), err)
		}
		return dropTableError(err, b, outcome, "lock "+target+" to check it before changing it")
	}
	if err := body(ctx, tx, target); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		// INV: LK-4 — a COMMIT that did not return success may still have
		// landed, so the change is never reported as rolled back.
		return &CommitOutcomeUnknownError{Err: fmt.Errorf("commit the change to %s: %w", target, err)}
	}
	return nil
}

// refuseNonTableBeforeLock refuses a name that now stands for a relation
// other than a table, before the attempt locks it. LOCK TABLE on a view
// also locks every relation the view reads, in the same mode, so locking a
// view that replaced the reviewed table would queue ACCESS EXCLUSIVE on the
// tables under it. A name that is missing is left to the lock, which
// reports it. The check under the lock still runs: the name can be
// replaced between this read and the lock.
func refuseNonTableBeforeLock(ctx context.Context, tx pgx.Tx, schema, table, target string, b Budget, outcome removal) error {
	var kind string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT c.relkind::pg_catalog.text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2`, schema, table).Scan(&kind)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return dropTableError(err, b, outcome, "read the kind of "+target+" before locking it")
	case kind == "r" || kind == "p":
		return nil
	}
	return fmt.Errorf("%w: %s is no longer a table (relkind %q), read before locking it; %s; re-plan", ErrDroppedObjectDrift, target, kind, outcome.nothing())
}

// refuseDroppedTableDrift reads schema.table under the lock the caller
// holds and refuses unless it still has the reviewed definition and is a
// table whose drop removes nothing beyond it and changes no table above it.
// Each refusal says that outcome, the attempt's removal, did not happen.
func refuseDroppedTableDrift(ctx context.Context, tx pgx.Tx, schema, table, definition, target string, b Budget, outcome removal) error {
	m, err := schemadiff.IntrospectTx(ctx, tx, schema, table)
	switch {
	case errors.Is(err, schemadiff.ErrTableNotFound):
		return fmt.Errorf("%w: %s, read under its lock; %s", ErrTableNotFound, target, outcome.nothing())
	case errors.Is(err, schemadiff.ErrNotTable):
		return fmt.Errorf("%w: %s is no longer a table; %s; re-plan: %w", ErrDroppedObjectDrift, target, outcome.nothing(), err)
	case err != nil:
		return dropTableError(err, b, outcome, "read "+target+" before removing it")
	}
	if live := schemadiff.DroppedTableDefinition(m); live != definition {
		return fmt.Errorf("%w: %s is now\n%s\nnot the\n%s\nthe plan reviewed; %s; re-plan",
			ErrDroppedObjectDrift, target, live, definition, outcome.nothing())
	}
	if m.PartitionKey != "" {
		return fmt.Errorf("%w: %s is partitioned, and dropping a partitioned table drops its partitions, "+
			"which the plan did not review; %s", ErrDroppedObjectHasDescendants, target, outcome.likeTheDrop())
	}
	if len(m.InheritanceChildren) != 0 {
		return fmt.Errorf("%w: %s has inheritance children, and dropping it would drop them too, "+
			"which the plan did not review; %s", ErrDroppedObjectHasDescendants, target, outcome.likeTheDrop())
	}
	if hasParent(m) {
		return fmt.Errorf("%w: %s; dropping it removes rows the table above it holds, which the plan did not review; %s",
			ErrDroppedTableHasParent, target, outcome.likeTheDrop())
	}
	return nil
}

// hasParent reports whether the table's rows are also rows of a table above
// it: it is a partition, or an inheritance child.
func hasParent(m schemadiff.Model) bool {
	return m.IsPartition || len(m.InheritsParents) != 0
}

// dropTableError types a failed statement of a table drop attempt: a
// budget, a missing table or schema, or the server's refusal over objects
// that depend on the table, the last two saying outcome did not happen.
// Anything else names what failed.
func dropTableError(err error, b Budget, outcome removal, what string) error {
	if budgetErr := asBudgetError(err, b); budgetErr != nil {
		return fmt.Errorf("%s: %w", what, budgetErr)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case sqlstateUndefinedTable, sqlstateInvalidSchemaName:
			return fmt.Errorf("%s: %w; %s: %w", what, ErrTableNotFound, outcome.nothing(), err)
		case sqlstateDependentObjectsStillExist:
			return fmt.Errorf("%s: %w; %s: %w", what, ErrDroppedTableHasDependents, outcome.nothing(), err)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

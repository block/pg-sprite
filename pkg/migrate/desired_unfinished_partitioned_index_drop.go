package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// dropPlannedUnfinishedPartitionedIndex runs the drop of an unfinished
// partitioned index build's leftover, statement ps of an admitted plan at the
// given step: the invalid index of a partitioned table that the desired file
// no longer declares, which the plan carries with the execution
// unfinished-partitioned-index-drop. The executor drops it only once it has
// proven no build of it is still running, under the table's advisory lock and
// the run's brief budgets (executor.DropUnfinishedPartitionedIndex).
//
// The caller has admitted the plan against the destructive acknowledgement and
// the pinned fingerprint, so this audits the acknowledgement and reports it on
// the verdict. A commit is the executed verdict naming the partition indexes
// the drop removed with the parent's. An exhausted lock budget and a replica
// identity index are refusals, with nothing dropped; every other failure,
// another session holding the table's lock (table-lock-held) and a build still
// running on the tree (invalid-index-build-in-flight) included, is a failed
// verdict and an error, with nothing dropped unless the commit's outcome is
// unknown.
func dropPlannedUnfinishedPartitionedIndex(ctx context.Context, pool *pgxpool.Pool, report plan.Report, ps plan.Statement,
	st statement.Statement, opts Options, step int) (verdict.Verdict, error) {
	index, definition, err := plannedUnfinishedPartitionedIndexDrop(report, ps, st)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	return executeUnfinishedPartitionedIndexDrop(ctx, pool, st, ps.SQL, slices.Clone(ps.ExecSQL), report.Schema, report.Table, index, definition, opts, step)
}

// executeUnfinishedPartitionedIndexDrop runs the proven drop of index, the
// leftover of an unfinished build on the partitioned table schema.name, for
// the statement st, which the verdict names as sql, and maps its outcome to
// the verdict both front doors report, whose executed SQL is executed: the
// plan's executable SQL for a desired-state drop, and the statement the
// executor runs for an imperative one. definition is the one the caller read
// for the index, which the executor reads again under the table's lock. The
// caller has admitted the drop against the destructive acknowledgement and
// checked Options.Connection against the pool.
func executeUnfinishedPartitionedIndexDrop(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, sql string, executed []string,
	schema, name, index, definition string, opts Options, step int) (verdict.Verdict, error) {
	table := schema + "." + name
	auditAllowDestructive(opts.audit(), st, table)
	budget := blockingDropBudget(opts)

	opts.startStep(step, sql)
	rep, err := executor.DropUnfinishedPartitionedIndex(ctx, opts.Connection, pool, schema, name, index, definition, budget)
	logger := opts.logger()
	if errors.Is(err, executor.ErrUnsupportedAcceptedBlocking) {
		v := admissionRefusalVerdict(st, err, verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), false)
		v.Table, v.AllowedDestructive = table, true
		return v, nil
	}
	if budgetErr, ok := errors.AsType[*executor.BudgetError](err); ok && budgetErr.Cause == executor.CauseLock {
		// INV: LK-2 — the lock was never granted, so nothing was dropped.
		v := budgetVerdict(st, budgetErr, false, false)
		v.Table, v.AllowedDestructive = table, true
		logger.Debug("unfinished partitioned index drop refused", "table", table, "index", index, "reason", string(v.Reason))
		return v, nil
	}
	if err != nil {
		v := failureVerdict(st, err, executor.SequenceReport{}, false)
		v.Table, v.AllowedDestructive = table, true
		v.Detail = unfinishedPartitionedIndexDropFailureDetail(err, table, index)
		v = WithServerError(v, err)
		logger.Debug("unfinished partitioned index drop failed", "table", table, "index", index, "code", v.Code)
		return v, fmt.Errorf("drop the unfinished partitioned index %s on %s: %w", index, table, err)
	}
	logger.Debug("unfinished partitioned index drop committed", "table", table, "index", index, "elapsed", rep.Duration)
	return verdict.Verdict{
		Outcome:            verdict.OutcomeExecuted,
		Statement:          sql,
		Table:              table,
		AllowedDestructive: true,
		ExecutedSQL:        executed,
		Detail: fmt.Sprintf("index %s was an unfinished partitioned index build's invalid leftover, and no build of it was running: "+
			"the plain DROP INDEX ran in %s under the table's lock with budgets (lock %s, statement %s), which held %s and every "+
			"partition of it for the catalog change only, and the drop removed %s",
			index, rep.Duration.Round(time.Millisecond), budget.LockTimeout, budget.StatementTimeout, table,
			droppedIndexesSummary(index, rep.PartitionIndexes)),
	}, nil
}

// plannedUnfinishedPartitionedIndexDrop returns the index the plan statement
// drops and the definition the plan carried for it, after checking the
// statement is the shape this path runs: a plain DROP INDEX of one invalid
// index in the plan's own schema, with no replacement or redefinition, that carries the
// unfinished-partitioned-index-drop execution with itself as its one step.
// Anything else breaches the planner's contract, and nothing runs.
func plannedUnfinishedPartitionedIndexDrop(report plan.Report, ps plan.Statement, st statement.Statement) (index, definition string, err error) {
	rel := st.IndexRelation()
	if st.Kind() != statement.KindDropIndex || st.Concurrent() || rel.Kind != statement.IndexRelationIndex ||
		rel.Name == "" || rel.Schema != report.Schema || st.IndexTarget() != statement.IndexTargetSingleRelation {
		return "", "", fmt.Errorf("%w: planned unfinished partitioned index drop %q is not a plain DROP INDEX of one index in schema %s",
			executor.ErrInvariantViolation, ps.SQL, report.Schema)
	}
	if ps.Drops == nil || ps.Drops.Kind != schemadiff.DroppedIndex || ps.Drops.Name != rel.Name || ps.Drops.Definition == "" || !ps.Drops.Invalid {
		return "", "", fmt.Errorf("%w: planned unfinished partitioned index drop %q carries no definition of an invalid index %s",
			executor.ErrInvariantViolation, ps.SQL, rel.Name)
	}
	if ps.ReplacedBy != "" || ps.Replacement != nil {
		return "", "", fmt.Errorf("%w: planned unfinished partitioned index drop %q carries a replacement, which this drop does not check",
			executor.ErrInvariantViolation, ps.SQL)
	}
	if ps.Drops.Redefined {
		return "", "", fmt.Errorf("%w: planned unfinished partitioned index drop %q makes way for a redefinition of %s, which takes the blocking drop",
			executor.ErrInvariantViolation, ps.SQL, rel.Name)
	}
	if ps.Execution != planner.ExecutionUnfinishedPartitionedIndexDrop || len(ps.ExecSQL) != 1 || ps.ExecSQL[0] != ps.SQL {
		return "", "", fmt.Errorf("%w: planned unfinished partitioned index drop %q does not run as itself with the %s execution",
			executor.ErrInvariantViolation, ps.SQL, planner.ExecutionUnfinishedPartitionedIndexDrop)
	}
	return rel.Name, ps.Drops.Definition, nil
}

// unfinishedPartitionedIndexDropFailureDetail says what a failed drop of an
// unfinished partitioned index build's leftover left behind. Every failure
// before the commit rolled back or never began, so the index stands; a
// commit the client could not confirm may have landed.
func unfinishedPartitionedIndexDropFailureDetail(err error, table, index string) string {
	if _, ok := errors.AsType[*dbconn.TableLockHeldError](err); ok {
		return fmt.Sprintf("another session holds the table lock of %s, as a partitioned index build does for its whole run, so nothing was dropped and index %s still stands; "+
			"run the drop again once that session has ended, or find it with pg-sprite status or in pg_stat_activity", table, index)
	}
	if errors.Is(err, executor.ErrInvalidIndexBuildInFlight) {
		return fmt.Sprintf("a backend is building an index on %s or one of its partitions, so nothing was dropped and index %s still stands; "+
			"run the drop again once that build has ended", table, index)
	}
	return blockingIndexDropFailureDetail(err, table, index)
}

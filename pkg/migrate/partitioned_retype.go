package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file is the imperative door's route for the online retype of a
// partitioned table's column (executor.RetypePartitionedColumn): an ALTER
// TABLE that only retypes columns, routed to copy-and-swap only because a
// partitioned index reads a retyped column
// (planner.Decision.RebuildsPartitionedIndexes), runs as that retype when
// every such index is plain or unique. A constraint's index keeps the
// partitioned-index-rebuild refusal (partitioned_index_rebuild.go).

// runsPartitionedRetype reports whether [Run] runs a routed statement as the
// online partitioned retype: it does not resume a stopped copy-and-swap run,
// no acknowledged override (Options.Force) runs the submitted form instead,
// the router sends it to copy-and-swap only for retypes that rebuild
// partitioned indexes, every operation retypes a column, the statement does
// not name its table with ONLY, and every such index is one the retype
// carries across. It holds whether or not the policy
// opens copy-and-swap, which refuses a partitioned parent either way. Run and
// the dry run's copy-and-swap gates ask it, so the two agree on the
// statements the route runs.
func runsPartitionedRetype(rs router.Statement, resumes bool, opts Options) bool {
	if resumes || opts.Force != "" {
		return false
	}
	if rs.Disposition != router.DispositionExecute || rs.Backend != router.BackendCopyAndSwap {
		return false
	}
	if !rebuildsPartitionedIndexesOnly(rs.Decisions) || !onlyColumnRetypes(rs.Decisions) {
		return false
	}
	ops, err := statement.ParseOps(rs.Statement)
	if err != nil {
		// A statement the gate cannot read back is left to the refusal.
		return false
	}
	if namesTableWithOnly(ops) {
		return false
	}
	return allRetypeOnline(rebuiltIndexes(rs.Decisions))
}

// namesTableWithOnly reports whether an ALTER TABLE's operations name its
// table with ONLY. PostgreSQL refuses a column retype on ONLY a table that
// has partitions, since each partition's column must change with it, so the
// online retype never runs one.
func namesTableWithOnly(ops []statement.Op) bool {
	for _, op := range ops {
		if op.Only {
			return true
		}
	}
	return false
}

// RunsPartitionedRetype reports whether [Run] runs st, routed as rs, as the
// online partitioned retype, given the stopped-run state read for its table
// and the run's options. The imperative dry run asks it to plan the
// statement as the partitioned-retype execution
// (plan.RoutePartitionedRetype), so the plan and the run agree.
func RunsPartitionedRetype(st statement.Statement, read StoppedRun, rs router.Statement, opts Options) (bool, error) {
	stopped, err := read.forStatement(st)
	if err != nil {
		return false, err
	}
	return runsPartitionedRetype(rs, stopped.resumedBy(st), opts), nil
}

// onlyColumnRetypes reports whether every operation retypes a column, the
// one statement shape the online retype runs.
func onlyColumnRetypes(decisions []planner.Decision) bool {
	for _, d := range decisions {
		if d.Kind != statement.OpAlterColumnType {
			return false
		}
	}
	return true
}

// allRetypeOnline reports whether the online retype carries every index
// across: each is a standalone plain or unique index. A constraint's index
// is tied to its constraint, so it cannot be replaced by a copy, and an
// index of a kind pg-sprite does not know is not assumed carriable.
func allRetypeOnline(indexes []preflight.PartitionedIndex) bool {
	for _, x := range indexes {
		if x.Kind != preflight.PartitionedIndexPlain && x.Kind != preflight.PartitionedIndexUnique {
			return false
		}
	}
	return true
}

// partitionedRetype runs a statement runsPartitionedRetype admits as the
// online partitioned retype and ends in one verdict. Long work on a large
// table is the retype's purpose, so it is not size guarded. A partitioned
// index whose tree the retype cannot carry across is refused with cause
// partitioned-index-rebuild before any copy is built; every other stop is a
// failed verdict, since the copies built so far stay.
func partitionedRetype(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, rs router.Statement,
	opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	pt, err := preflight.CheckTable(ctx, pool, st.Schema(), st.Table(), preflight.NoSizeLimit)
	if err != nil {
		return verdict.Verdict{}, err
	}
	// The retype builds every copy concurrently and runs the ALTER TABLE,
	// which only the table's owner may do.
	priv, err := preflight.CheckPrivileges(ctx, pool, st.Schema(), st.Table(),
		preflight.Requirement{Tier: preflight.TierIndexBuild})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(st, privErr, false), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	logger.Debug("privilege preflight passed", "role", priv.Role(), "owner", priv.Owner(), "tier", preflight.TierIndexBuild.String())
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	logger.Debug("routing a retype that rebuilds partitioned indexes to the online partitioned retype", "table", qualified(st))
	start := time.Now()
	rep, err := executor.RetypePartitionedColumn(ctx, opts.Connection, pool, pt, st,
		opts.Budget.Brief, opts.retry(), opts.Budget.Concurrent, opts.runStep(step))
	elapsed := time.Since(start)
	if err != nil {
		if executor.OutcomeCode(err) == executor.CodePartitionedRetypeIndexShape {
			v := refusedVerdict(st, partitionedIndexRebuildRefusal(), partitionedRetypeShapeDetail(err))
			v.PartitionedIndexes = rebuiltIndexes(rs.Decisions)
			logger.Debug("online partitioned retype refused", "reason", string(v.Reason), "cause", string(v.Cause), "elapsed", elapsed)
			return v, nil
		}
		v := partitionedRetypeFailureVerdict(st, err)
		logger.Debug("online partitioned retype failed", "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(st), err)
	}
	logger.Debug("online partitioned retype committed", "table", qualified(st), "indexes", len(rep.Indexes), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    partitionedRetypeDetail(rep),
		// The retype deletes the column's statistics, and autovacuum never
		// analyzes a partitioned parent, so the run refreshes them as the
		// native retype does.
		StatisticsRefresh: refreshRetypedStatistics(ctx, pool, pt, st, opts.Budget.Brief, logger),
	}, nil
}

// partitionedRetypeShapeDetail is the refusal's prose for a partitioned
// index the retype cannot carry across: what stopped it, then the run that
// is left.
func partitionedRetypeShapeDetail(err error) string {
	return partitionedIndexRebuildCause + "\n" +
		"pg-sprite runs this retype online by replacing each partition's index with a copy built concurrently, " +
		"and it cannot carry this index across: " + err.Error() + "; nothing was built\n" +
		"to run it, run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote
}

// partitionedRetypeDetail says what a finished retype did, in one sentence.
func partitionedRetypeDetail(rep executor.PartitionedRetypeReport) string {
	copies, built := 0, 0
	for _, idx := range rep.Indexes {
		copies += idx.Copies
		built += idx.CopiesBuilt
	}
	return fmt.Sprintf("the table is partitioned, so pg-sprite built a copy of each partition's index while writes continued, "+
		"then retyped the column and attached the copies in place of the partitioned indexes in one brief transaction that built no index "+
		"(partitioned indexes: %d, copies: %d, built by this run: %d); every partitioned index is valid",
		len(rep.Indexes), copies, built)
}

// partitionedRetypeFailureVerdict is the failed verdict for an online
// partitioned retype that stopped. The column and the partitioned indexes
// change only in the swap's one transaction, so short of a COMMIT whose
// outcome is unknown, or a table lock lost while the retype ran, they are
// as they were; the copies built so far stay, and running the same
// statement again keeps them. A lost lock replaces whatever the swap
// returned, its success included, so it says nothing about whether the
// swap committed.
func partitionedRetypeFailureVerdict(st statement.Statement, err error) verdict.Verdict {
	v := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.OutcomeCode(err)),
		Statement: st.SQL(),
		Table:     qualified(st),
	}
	if _, commitUnknown := errors.AsType[*executor.CommitOutcomeUnknownError](err); commitUnknown {
		v.Detail = fmt.Sprintf("outcome unknown: the COMMIT of the retype's swap did not return success, so whether the column was retyped "+
			"cannot be established from the client; inspect the column's type and the indexes of %s and its partitions before running the same statement again", v.Table)
		return v
	}
	if errors.Is(err, dbconn.ErrTableLockLost) {
		v.Detail = fmt.Sprintf("outcome unknown: the table lock of %s was lost while the online partitioned retype ran, so whether its swap committed "+
			"cannot be established from the client; inspect the column's type and the indexes of %s and its partitions before running the same statement again", v.Table, v.Table)
		return v
	}
	if errors.Is(err, dbconn.ErrSessionStartHidden) {
		v.Detail = sessionStartHiddenDetail("online partitioned retype")
		return v
	}
	kept := fmt.Sprintf("the column and the partitioned indexes of %s are unchanged, and the index copies built so far stay on their partitions", v.Table)
	if executor.Code(v.Code).Permanent() {
		v.Detail = fmt.Sprintf("the online partitioned retype stopped on a cause that a rerun does not clear (%s); %s: "+
			"fix the cause the error names, then run the same statement again, which keeps them", v.Code, kept)
		return v
	}
	v.Detail = fmt.Sprintf("the online partitioned retype stopped before its swap committed; %s: run the same statement again, which keeps them", kept)
	return v
}

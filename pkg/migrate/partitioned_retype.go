package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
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
	if !plan.RetypesPartitionedOnline(rs.Decisions) {
		return false
	}
	ops, err := statement.ParseOps(rs.Statement)
	if err != nil {
		// A statement the gate cannot read back is left to the refusal.
		return false
	}
	return !namesTableWithOnly(ops)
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

// partitionedRetype runs a statement runsPartitionedRetype admits as the
// online partitioned retype and ends in one verdict. Long work on a large
// table is the retype's purpose, so it is not size guarded. A partitioned
// index whose tree the retype cannot carry across is refused with cause
// partitioned-index-rebuild, before any copy is built or, when the tree
// changed since, at the swap; every other stop is a failed verdict, since
// the copies built so far stay. Either verdict names the copies that stand.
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
			v := partitionedRetypeShapeVerdict(st, rs.Decisions, err)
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

// AdmitPartitionedRetypeCatalog is the catalog half of the online
// partitioned retype's admission for the imperative dry run, for st, which
// plan.RoutePartitionedRetype routed to the partitioned-retype execution
// with decisions: it reads the partitioned indexes and partition indexes
// the retype rebuilds from the live catalog on pool
// (executor.AdmitPartitionedRetype), and refuses a shape the retype cannot
// carry across with the verdict [Run] ends in when the retype refuses it
// before it builds the first copy. The retype reads the same again under
// its table lock, and that reading decides. schema, the verdict, the
// boolean, and the error mean what they mean for [AdmitRoutedSteps].
func AdmitPartitionedRetypeCatalog(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, decisions []planner.Decision) (verdict.Verdict, bool, error) {
	target, err := resolveAdmissionTarget(st, schema, "admit the online partitioned retype")
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	err = executor.AdmitPartitionedRetype(ctx, pool, target.SQL())
	if err == nil {
		return verdict.Verdict{}, false, nil
	}
	if executor.OutcomeCode(err) != executor.CodePartitionedRetypeIndexShape {
		return verdict.Verdict{}, false, err
	}
	return partitionedRetypeShapeVerdict(target, decisions, err), true, nil
}

// partitionedRetypeShapeVerdict is the refusal of st, whose decisions name
// the partitioned indexes it rebuilds, when the online partitioned retype
// cannot carry an index across (err).
func partitionedRetypeShapeVerdict(st statement.Statement, decisions []planner.Decision, err error) verdict.Verdict {
	v := refusedVerdict(st, partitionedIndexRebuildRefusal(), partitionedRetypeShapeDetail(qualified(st), err))
	v.PartitionedIndexes = plan.RebuiltPartitionedIndexes(decisions)
	v.RetypeIndexCopies = retypeCopyNames(err)
	return v
}

// partitionedRetypeShapeDetail is the refusal's prose for a partitioned
// index the retype cannot carry across: what stopped it, the copies that
// stand on the partitions of table, then the run that is left.
func partitionedRetypeShapeDetail(table string, err error) string {
	return partitionedIndexRebuildCause + "\n" +
		"pg-sprite runs this retype online by replacing each partition's index with a copy built concurrently, " +
		"and it cannot carry this index across: " + err.Error() + "; " +
		retypeCopiesLeft(table, err, "nothing was built", "a rerun of the same statement once the index can be carried across") + "\n" +
		"to run it, run this statement under --force SCHEMA.TABLE, " + partitionedIndexForceNote
}

// retypeCopiesLeft says which index copies a stopped online partitioned
// retype, whose error is err, left on the partitions of table, and how to
// back them out: none says what to report when no copy stands, and rerun
// names the run that reuses them.
func retypeCopiesLeft(table string, err error, none, rerun string) string {
	stopped, ok := errors.AsType[*executor.PartitionedRetypeStoppedError](err)
	if !ok {
		return none
	}
	if len(stopped.Copies) == 0 {
		return fmt.Sprintf("the index copies on the partitions of %s could not be read back, so whether any stands is unknown (%v); "+
			"list them as docs/limitations.md's \"Leftover index copies\" shows", table, stopped.ReadBack)
	}
	drops := make([]string, 0, len(stopped.Copies))
	for _, c := range stopped.Copies {
		drops = append(drops, c.Drop+";")
	}
	left := fmt.Sprintf("these index copies stand on the partitions of %s: %s; %s reuses them, "+
		"or, with no run on %s in progress, drop each one: %s",
		table, strings.Join(retypeCopyNames(err), ", "), rerun, table, strings.Join(drops, " "))
	if stopped.ReadBack != nil {
		left += fmt.Sprintf("; the copies could not be read back, so this list holds the copies this run built or found, "+
			"and it may miss one or name one already gone (%v)", stopped.ReadBack)
	}
	return left
}

// retypeCopyNames names, schema-qualified with every identifier quoted, each
// index copy a stopped online partitioned retype, whose error is err, left
// standing; nil when it names none.
func retypeCopyNames(err error) []string {
	stopped, ok := errors.AsType[*executor.PartitionedRetypeStoppedError](err)
	if !ok {
		return nil
	}
	var names []string
	for _, c := range stopped.Copies {
		names = append(names, pgx.Identifier{c.Schema, c.Index}.Sanitize())
	}
	return names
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
// as they were. The copies built so far stay: running the same statement
// again reuses them, so they are not dropped, and the verdict names each
// with the DROP INDEX CONCURRENTLY that backs it out. A lost lock replaces
// whatever the swap returned, its success included, so it says nothing
// about whether the swap committed; it and an unknown COMMIT advise no
// drop, since the copies may have been attached.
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
	v.RetypeIndexCopies = retypeCopyNames(err)
	stopped, rerun := "stopped before its swap committed", "run the same statement again"
	if executor.Code(v.Code).Permanent() {
		stopped = fmt.Sprintf("stopped on a cause that a rerun does not clear (%s)", v.Code)
		rerun = "fix the cause the error names, then run the same statement again"
	}
	v.Detail = fmt.Sprintf("the online partitioned retype %s; the column and the partitioned indexes of %s are unchanged; %s",
		stopped, v.Table, retypeCopiesLeft(v.Table, err, "no index copy stands on the partitions: "+rerun, rerun+", which"))
	return v
}

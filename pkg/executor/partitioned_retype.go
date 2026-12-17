package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// This file is the online retype of a partitioned table's column that
// PostgreSQL relabels in place on a plain table, such as widening a varchar.
// On a partitioned table the same ALTER COLUMN TYPE rebuilds every index
// attached to a partitioned index that reads the column, under ACCESS
// EXCLUSIVE on the whole tree. The retype first builds, concurrently, a
// standalone copy of each such index on every leaf partition
// (partitioned_retype_copies.go), then runs the statement as one bounded
// native attempt whose transaction drops the partitioned indexes ahead of it
// and, after it, creates them again with ON ONLY and attaches the copies,
// which the statement relabeled in place (partitioned_retype_swap.go).

// ErrRetypeTreeChanged is returned when the partition tree, or the
// partitioned indexes that read the retyped columns, changed between the
// copies' builds and the swap: a partition with no copy, a copy whose
// partition left the tree, or a partitioned index gained or lost. It is
// also returned when no partitioned index reads a retyped column when the
// run begins. The swap changes nothing, and a rerun reuses the copies
// already built and copies what changed.
var ErrRetypeTreeChanged = errors.New("the partition tree or its partitioned indexes changed since the copies were built")

// PartitionedRetypeReport says what an online retype of a partitioned
// table's column did. It is returned only after the swap committed, so it
// means "retyped, with every partitioned index valid again".
type PartitionedRetypeReport struct {
	// Indexes lists the partitioned indexes the retype carried across, in
	// name order.
	Indexes []RetypedPartitionedIndex `json:"indexes"`
	// Duration is the wall-clock time of the whole retype. It encodes as
	// integer nanoseconds.
	Duration time.Duration `json:"duration_ns"`
}

// RetypedPartitionedIndex is one partitioned index the retype carried
// across.
type RetypedPartitionedIndex struct {
	// Schema and Index identify the partitioned index.
	Schema string `json:"schema"`
	Index  string `json:"index"`
	// Copies is the number of leaf partitions whose index was replaced by
	// its copy; CopiesBuilt of them this run built, and the rest an earlier
	// run did.
	Copies      int `json:"copies"`
	CopiesBuilt int `json:"copies_built"`
}

// RetypePartitionedColumn runs st, an ALTER TABLE on the preflighted
// partitioned table whose every subcommand is an ALTER COLUMN TYPE without
// USING, without rebuilding an index under the statement's lock. The caller
// runs it only for a retype PostgreSQL relabels in place on a plain table
// and that rebuilds partitioned indexes here; the swap's own check refuses
// one that rebuilds anything else.
//
// It holds the parent's advisory table lock (LK-1) for its whole run; cfg is
// the connection target that lock's dedicated session dials. Under the lock
// it:
//
//  1. finds the partitioned indexes, on the table or on a partitioned table
//     below it, that read a retyped column, and refuses, with
//     ErrRetypeIndexShape, one whose shape the swap cannot carry across;
//  2. builds each one's copies concurrently, each under budget cb, reusing
//     those an earlier run built;
//  3. runs st as bounded native attempts under b and retry. Each attempt
//     takes ACCESS EXCLUSIVE on the tree, refuses with ErrRetypeTreeChanged a
//     tree the copies no longer cover, drops the partitioned indexes, runs
//     st, proves that no index on the tree was rebuilt, creates each
//     partitioned index again with ON ONLY under its own name and comment,
//     attaches the copies under their indexes' names and comments, and
//     commits only once each partitioned index is valid.
//
// A failure before the commit changes nothing but the copies, which a rerun
// of the same statement finds and keeps; once the run read the partitioned
// indexes, the error is a *PartitionedRetypeStoppedError naming each copy
// that stands, unless none does. The pool must come from pkg/dbconn
// and hold at least two connections, the concurrent build's minimum.
func RetypePartitionedColumn(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement,
	b Budget, retry RetryPolicy, cb ConcurrentBudget, at RunStep) (PartitionedRetypeReport, error) {
	var rep PartitionedRetypeReport
	if err := at.validate(); err != nil {
		return rep, err
	}
	if err := b.validate(); err != nil {
		return rep, err
	}
	if err := retry.validate(); err != nil {
		return rep, err
	}
	if err := cb.validate(); err != nil {
		return rep, err
	}
	// INV: LK-2 — caller-owned mode is bounded by the caller's cancellation
	// signal, so a context without one is refused before any session use.
	if cb.CallerOwned && ctx.Done() == nil {
		return rep, ErrCallerOwnedNeedsCancellableContext
	}
	columns, err := admitPartitionedRetype(st, pt)
	if err != nil {
		return rep, err
	}
	// INV: LK-2 — a copy's build needs its session and the reserved verdict
	// session at once.
	if pool.Config().MaxConns < buildMinConns {
		return rep, fmt.Errorf("partitioned retype needs %d connections (build session and reserved verdict session), pool holds %d: %w",
			buildMinConns, pool.Config().MaxConns, ErrPoolTooSmall)
	}
	start := time.Now()
	if at.Tracker != nil {
		start = at.Tracker.Now()
	}
	var stop retypeStop
	err = runUnderParentLock(ctx, cfg, pool, pt.Schema(), pt.Table(), "the partitioned retype", func(lockedCtx context.Context) error {
		var runErr error
		rep, stop, runErr = runPartitionedRetype(lockedCtx, pool, pt, st, columns, b, retry, cb, at)
		return runErr
	})
	if err != nil {
		return rep, stop.withCopies(ctx, pool, err)
	}
	rep.Duration = elapsedSince(at.Tracker, start)
	return rep, nil
}

// admitPartitionedRetype is the executor's own admission check: st is an
// ALTER TABLE on the preflighted table, which is partitioned, and every
// subcommand retypes a column without USING and without ONLY. It returns
// the retyped columns.
func admitPartitionedRetype(st statement.Statement, pt preflight.PreflightedTable) ([]string, error) {
	// INV: ST-7 — the executor runs exactly the statement that was gated,
	// and only against the table the preflight proof verified.
	if st.Kind() != statement.KindAlterTable || st.Schema() == "" || st.Schema() != pt.Schema() || st.Table() != pt.Table() {
		return nil, fmt.Errorf("%w: ST-7: statement targets %q but preflight verified %q",
			ErrInvariantViolation, qualifiedName(st.Schema(), st.Table()), qualifiedName(pt.Schema(), pt.Table()))
	}
	if !pt.Partitioned() {
		return nil, fmt.Errorf("%w: %s is not a partitioned table", ErrInvariantViolation, qualifiedName(pt.Schema(), pt.Table()))
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the retype %q: %w", st.SQL(), err)
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("%w: %q has no subcommand", ErrInvariantViolation, st.SQL())
	}
	columns := make([]string, 0, len(ops))
	for _, op := range ops {
		if op.Kind != statement.OpAlterColumnType || op.HasUsing || op.Only {
			return nil, fmt.Errorf("%w: %q is not only column retypes without USING or ONLY", ErrInvariantViolation, st.SQL())
		}
		columns = append(columns, op.Column)
	}
	return columns, nil
}

// runPartitionedRetype is the retype under the parent's lock. It also
// returns what it knows of its copies, for the error of a stop.
func runPartitionedRetype(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, st statement.Statement, columns []string,
	b Budget, retry RetryPolicy, cb ConcurrentBudget, at RunStep) (PartitionedRetypeReport, retypeStop, error) {
	var rep PartitionedRetypeReport
	var stop retypeStop
	tx := briefTx{pool: pool}
	var (
		tableOID uint32
		indexes  []retypeIndexTree
	)
	err := tx.read(ctx, "read the partitioned indexes "+st.SQL()+" rebuilds", func(ctx context.Context, q querier) error {
		var err error
		if tableOID, err = retypeTableOID(ctx, q, pt.Schema(), pt.Table()); err != nil {
			return err
		}
		indexes, err = readRetypeIndexTrees(ctx, q, tableOID, columns)
		return err
	})
	if err != nil {
		return rep, stop, err
	}
	if len(indexes) == 0 {
		return rep, stop, fmt.Errorf("%w: no partitioned index under %s reads a retyped column", ErrRetypeTreeChanged, qualifiedName(pt.Schema(), pt.Table()))
	}
	for _, idx := range indexes {
		stop.roots = append(stop.roots, idx.root())
	}
	for _, idx := range indexes {
		if err := idx.requireCarriable(); err != nil {
			return rep, stop, err
		}
	}

	copies := make(map[uint32][]retypeIndexCopy, len(indexes))
	builtFor := make(map[uint32]string, len(indexes))
	for _, idx := range indexes {
		root := idx.root()
		built, err := buildRetypeIndexCopies(ctx, pool, root.schema, root.name, cb, at.Tracker)
		stop.known = append(stop.known, built...)
		if err != nil {
			return rep, stop, err
		}
		copies[root.oid] = built
		builtFor[root.oid] = root.qualified()
		rep.Indexes = append(rep.Indexes, retypedIndex(root, built))
	}

	if at.Tracker != nil {
		at.Tracker.StartStep(at.Step, progress.OperationBrief, st.SQL())
	}
	swap := retypeSwap{tableOID: tableOID, schema: pt.Schema(), table: pt.Table(), columns: columns, copies: copies,
		builtFor: builtFor, searchPath: AttemptSearchPath(pt.Schema(), nil)}
	locked, err := nativeLockedTables(st, pt.Schema(), pt.Table())
	if err != nil {
		return rep, stop, err
	}
	// INV: LK-2 — the swap requests its lock once no long-lived reader or
	// writer holds one on the tree, as every native step does.
	if err := awaitLockQueue(ctx, pool, locked, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(at.Tracker)); err != nil {
		return rep, stop, err
	}
	err = executeWithLockRetryObserved(ctx, retry, func(ctx context.Context) error {
		return executeBoundedAttemptAs(ctx, pool, st, b, swap.searchPath, "", swap.before, swap.after)
	}, sleepContext, func(attempt int) {
		if at.Tracker != nil {
			at.Tracker.SetAttempt(attempt)
		}
	})
	return rep, stop, err
}

// retypedIndex is the report entry for the partitioned index root and its
// copies.
func retypedIndex(root retypeIndexNode, copies []retypeIndexCopy) RetypedPartitionedIndex {
	r := RetypedPartitionedIndex{Schema: root.schema, Index: root.name, Copies: len(copies)}
	for _, cp := range copies {
		if cp.built {
			r.CopiesBuilt++
		}
	}
	return r
}

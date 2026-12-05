// This file is the imperative front door's proven drop of an unfinished
// partitioned index build's leftover: the plain DROP INDEX of an invalid
// index of a partitioned table, which GateWithCatalog lets through and Run
// executes with executor.DropUnfinishedPartitionedIndex, the drop a
// desired-state run takes for the same index. PostgreSQL clones every index
// of a partitioned table onto a partition created or attached later, valid
// or not, so a leftover unique index rejects writes on every new partition
// that the schema no longer asks for, and the obvious statement removes it.

package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// dropsAsProvenDrop reports whether a single-index DROP INDEX has the shape
// the proven drop of an unfinished partitioned index build's leftover runs:
// the plain form, since PostgreSQL rejects DROP INDEX CONCURRENTLY for a
// partitioned index, and no CASCADE, which would drop objects beyond the
// index.
func dropsAsProvenDrop(st statement.Statement) bool {
	return st.Kind() == statement.KindDropIndex && !st.Concurrent() && !st.Cascades()
}

// RunsUnfinishedPartitionedIndexDrop reports whether st has the shape of the
// proven drop of an unfinished partitioned index build's leftover, which
// [Run] executes rather than sending it through the classify-and-route
// pipeline: the plain DROP INDEX of one index, without CASCADE. It reads only
// the statement. Whether the index is such a leftover is what
// [GateWithCatalog] decides from the catalog, so ask this only of a statement
// the gate did not refuse; every DROP INDEX the gate lets through has this
// shape. A front door's dry run asks it to forecast that drop with
// [PlanUnfinishedPartitionedIndexDrop]. Asked first, it still drops nothing
// but the leftover: the admission refuses an index of a table that is not
// partitioned, and the executor refuses a partitioned index that is valid,
// but the refusal reads as drift rather than as the gate's refusal.
func RunsUnfinishedPartitionedIndexDrop(st statement.Statement) bool {
	return GateReadsCatalog(st) && dropsAsProvenDrop(st)
}

// admitUnfinishedPartitionedIndexDrop is the admission [Run] and
// [PlanUnfinishedPartitionedIndexDrop] share for the proven drop of an
// unfinished partitioned index build's leftover: it resolves the index's
// partitioned table on the pool's search_path, checks that an
// accept-blocking acknowledgement, which the drop does not need, and a
// destructive one each name that table, and refuses the drop while a
// copy-and-swap run on the table is stopped, then without the destructive
// acknowledgement, with the evidence of the index's use. It returns the
// table when the drop is admitted. It executes nothing.
func admitUnfinishedPartitionedIndexDrop(ctx context.Context, pool *pgxpool.Pool, st statement.Statement,
	opts Options) (acceptedTable, verdict.Verdict, bool, error) {
	locked, err := lockedTable(ctx, pool, st.IndexRelation())
	if err != nil {
		return acceptedTable{}, verdict.Verdict{}, false, err
	}
	table := locked.qualified()
	if locked.relkind != relkindPartitionedTable {
		return acceptedTable{}, verdict.Verdict{}, false, fmt.Errorf("%w: index %s is no longer an index of a partitioned table, it is on %s; nothing was executed",
			executor.ErrDroppedIndexDrift, st.IndexRelation().Name, table)
	}
	if opts.AcceptBlocking != "" && opts.AcceptBlocking != table {
		return acceptedTable{}, verdict.Verdict{}, false, acceptBlockingMismatch(table, opts.AcceptBlocking, st.Kind())
	}
	if opts.AllowDestructive != "" {
		if err := checkAllowDestructiveAck(table, opts.AllowDestructive); err != nil {
			return acceptedTable{}, verdict.Verdict{}, false, err
		}
	}
	heldVerdict, held, err := refuseOverStoppedRun(ctx, pool, st, locked.schema, locked.name)
	if err != nil {
		return acceptedTable{}, verdict.Verdict{}, false, err
	}
	if held {
		return acceptedTable{}, heldVerdict, true, nil
	}
	// INV: RF-10 — the proven drop discards the index and every partition
	// index attached under it, so it runs only when the destructive
	// acknowledgement names its table.
	if opts.AllowDestructive == "" {
		usage, err := preflight.ReadIndexUsage(ctx, pool, locked.relationOID)
		if err != nil {
			return acceptedTable{}, verdict.Verdict{}, false, fmt.Errorf("read usage of the index to drop on %s: %w; nothing was executed", table, err)
		}
		return acceptedTable{}, dropIndexDestructiveVerdict(st, table, usage), true, nil
	}
	return locked, verdict.Verdict{}, false, nil
}

// runUnfinishedPartitionedIndexDrop runs a DROP INDEX that [GateWithCatalog]
// let through as the proven drop of an unfinished partitioned index build's
// leftover, at the given step: once admitted, it checks Options.Connection,
// which the table's advisory lock dials, against the pool, reads the index's
// definition from the live catalog, and hands both to the executor, which
// takes the table's advisory lock, refuses while a build runs on the tree,
// and reads the index again under ACCESS EXCLUSIVE, by OID, still invalid
// and with that definition, before the plain DROP INDEX. It needs no
// accept-blocking acknowledgement: the drop holds the tree's lock for the
// catalog change only. The outcomes are the desired-state drop's.
func runUnfinishedPartitionedIndexDrop(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int) (verdict.Verdict, error) {
	locked, v, refused, err := admitUnfinishedPartitionedIndexDrop(ctx, pool, st, opts)
	if err != nil || refused {
		return v, err
	}
	if err := blockingDropBudget(opts).Validate(); err != nil {
		return verdict.Verdict{}, err
	}
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	index := st.IndexRelation().Name
	definition, err := readUnfinishedIndexDefinition(ctx, pool, locked.schema, locked.name, index)
	if err != nil {
		return verdict.Verdict{}, err
	}
	executed := []string{executor.PartitionedIndexDropSQL(locked.schema, index)}
	return executeUnfinishedPartitionedIndexDrop(ctx, pool, st, st.SQL(), executed, locked.schema, locked.name, index, definition, opts, step)
}

// readUnfinishedIndexDefinition reads the definition of index on the table
// schema.table as a plan renders it, under the search_path a plan's
// introspection reads it under, the schema then public, in a read-only
// transaction, so the executor's read under the table's lock compares like
// with like. An index no longer there is drift, and nothing was executed.
func readUnfinishedIndexDefinition(ctx context.Context, pool *pgxpool.Pool, schema, table, index string) (string, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", fmt.Errorf("begin the read of index %s.%s: %w", schema, index, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(schema, "public")); err != nil {
		return "", fmt.Errorf("set the search_path to read index %s.%s: %w", schema, index, err)
	}
	live, found, err := schemadiff.ReadDroppedObject(ctx, tx, schema, table, schemadiff.DroppedIndex, index)
	if err != nil {
		return "", fmt.Errorf("read the definition of index %s.%s: %w; nothing was executed", schema, index, err)
	}
	if !found {
		return "", fmt.Errorf("%w: %s has no index %s on %s any more; nothing was executed",
			executor.ErrDroppedIndexDrift, schema, index, table)
	}
	return live.Definition, nil
}

// PlanUnfinishedPartitionedIndexDrop is the dry run of a statement
// [RunsUnfinishedPartitionedIndexDrop] names: it ends in the refusal [Run]
// ends in before it executes — a stopped copy-and-swap run on the table, or
// the destructive-change refusal without opts.AllowDestructive naming the
// table — and otherwise returns the alter-source plan report of the drop,
// executable with the execution unfinished-partitioned-index-drop and its
// one step the statement itself, as a desired-state plan carries it. The
// acknowledgements that do not name the table are the errors Run returns.
// What the executor proves when it runs — that no session holds the table's
// advisory lock, that no build runs on the tree, that the index is still
// invalid — is read when the drop runs, not here. It executes nothing.
func PlanUnfinishedPartitionedIndexDrop(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options) (plan.Report, verdict.Verdict, bool, error) {
	if !RunsUnfinishedPartitionedIndexDrop(st) {
		return plan.Report{}, verdict.Verdict{}, false, fmt.Errorf("%w: %q is not the plain DROP INDEX of one index", executor.ErrInvariantViolation, st.SQL())
	}
	locked, v, refused, err := admitUnfinishedPartitionedIndexDrop(ctx, pool, st, opts)
	if err != nil || refused {
		return plan.Report{}, v, refused, err
	}
	canonical, err := statement.Canonical(st.SQL())
	if err != nil {
		return plan.Report{}, verdict.Verdict{}, false, err
	}
	// A DROP INDEX names no table, so there are no table facts to classify
	// it with; the planner reads it as the destructive drop it is.
	classified, err := planner.Classify(canonical, planner.Facts{})
	if err != nil {
		return plan.Report{}, verdict.Verdict{}, false, err
	}
	routed := router.Route([]planner.Plan{classified})
	ps, err := plan.FromRouted(routed.Statements[0])
	if err != nil {
		return plan.Report{}, verdict.Verdict{}, false, fmt.Errorf("plan statement %q: %w", canonical, err)
	}
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table = locked.schema, locked.name
	report.TableExists = new(true)
	report.Disposition = routed.Disposition
	report.Statements = append(report.Statements, ps)
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return plan.Report{}, verdict.Verdict{}, false, err
	}
	if err := plan.RouteAlterUnfinishedPartitionedIndexDrop(&report); err != nil {
		return plan.Report{}, verdict.Verdict{}, false, err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return report, verdict.Verdict{}, false, nil
}

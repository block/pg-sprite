package diffplan

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// PlanPartitions derives the routed convergence plan for a desired
// partitions file against the live partitioned table it names in schema:
// one CREATE TABLE ... PARTITION OF ... FOR VALUES (kind create-partition)
// for each declared partition the parent lacks, in file order
// (schemadiff.PartitionChanges), each routed to the online create of a
// partition (execution online-create-partition), which creates the table
// standalone and attaches it online rather than run the statement, whose
// ACCESS EXCLUSIVE on the parent would block every reader of the tree. The
// report's table is the parent.
//
// The plan never drops, detaches, or re-bounds a partition. A live
// partition the file does not declare, such as one a partition manager
// added, and a declared partition the parent has under another bound, such
// as a catch-all a partition manager moved, are reported as advisories and
// left alone, so an empty plan with advisories is a parent that carries
// partitions the file does not describe. A missing parent, a parent that is
// not partitioned, a plan that would create a partition beside a DEFAULT
// partition, and a declared bound that overlaps a live partition's return
// the *schemadiff.UnsupportedChangeError for the cause, and a declared
// bound the server rejects the *schemadiff.DesiredStatementError, before
// anything runs. Planning creates temporary tables in a transaction it
// rolls back, so a read-only connection does not serve it: a server that
// accepts no writes, or a role without TEMPORARY on the database, returns
// schemadiff.ErrPartitionScratchUnavailable. It does not close the pool.
func PlanPartitions(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredPartitions) (plan.Report, error) {
	if schema == "" {
		return plan.Report{}, errors.New("plan desired partitions: schema name is required")
	}
	if desired.Parent() == "" {
		return plan.Report{}, errors.New("plan desired partitions: desired state names no parent table")
	}
	changes, advisories, err := schemadiff.PartitionChanges(ctx, pool, schema, desired)
	if err != nil {
		return plan.Report{}, err
	}
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table = schema, desired.Parent()
	exists := true
	report.TableExists = &exists
	report.Advisories = advisories
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return plan.Report{}, err
	}
	var facts planner.Facts
	if len(changes) > 0 {
		live, err := schemadiff.Introspect(ctx, pool, schema, desired.Parent())
		if err != nil {
			return plan.Report{}, err
		}
		facts = planner.FactsFrom(live)
	}
	if report.Statements, report.Disposition, err = classifyChanges(changes, facts); err != nil {
		return plan.Report{}, err
	}
	if err := plan.RouteOnlineCreatePartition(&report); err != nil {
		return plan.Report{}, err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return report, nil
}

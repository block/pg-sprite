package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
)

// The foreign key step on a table to attach that is itself partitioned,
// before PostgreSQL 18. The attach adopts a validated foreign key of the
// table of the parent's definition and scans nothing for it; without one it
// creates the foreign key on every partition of the table and validates
// each under ACCESS EXCLUSIVE. Before 18 the server refuses ADD FOREIGN KEY
// ... NOT VALID on a partitioned table, so the step gives the table that
// foreign key through the partitioned foreign key build run on the table
// itself: each leaf's foreign key is added NOT VALID and validated, and the
// table's own ADD FOREIGN KEY adopts them in one brief transaction that
// scans nothing.

// attachFKNeedsBuild reports whether the table's foreign key needs the
// partitioned foreign key build: a partitioned table on a server that
// refuses NOT VALID on one.
func attachFKNeedsBuild(table partitionNode, serverMajor int) bool {
	return table.subPartitioned() && partitionedFKBuildNeeded(serverMajor)
}

// ensureAttachPartitionedFK gives the partitioned table, through the
// partitioned foreign key build under the derived name, the foreign key the
// parent's foreign key adopts at the attach. A rerun finds the table's
// foreign key and reports it found, and so does a table that already has
// one validated foreign key of the definition under any name, such as a
// partitioned table detached from a parent and attached again. The build's
// own refusals apply to the table's tree: a foreign table, a
// sub-partitioned partition, or an unfinished detach below it, and a
// partition holding a conflicting foreign key. Each leaf's VALIDATE is
// bounded by b and commits on its own. The build reports to tracker on
// runStep, which may be nil and 0.
func ensureAttachPartitionedFK(ctx context.Context, pool *pgxpool.Pool, fk resolvedFK, table partitionNode, b ValidateBudget,
	tracker *progress.Tracker, runStep int) (leafFKResult, error) {
	spec := fk.spec
	spec.name = derivedPartitionIndexName(fk.spec.name, table.oid)
	tx := briefTx{pool: pool}
	// INV: ST-7 — the build resolves the table and the referenced table by
	// name, refuses either name that no longer resolves to the OID the run
	// resolved, and keys every step on those OIDs; the reads before and
	// after it prove the name is still the table the run resolved, a
	// partitioned table and a partition of nothing.
	if err := proveAttachNode(ctx, tx, table); err != nil {
		return leafFKResult{}, err
	}
	req := partitionedFKRequest{schema: table.schema, table: table.name, spec: spec,
		tableOID: table.oid, refOID: fk.ref.oid, takeAnyName: true}
	rep, err := runPartitionedFK(ctx, pool, req, b, tracker, runStep)
	if err != nil {
		return leafFKResult{}, fmt.Errorf("build the foreign key of %s for %s: %w", table.qualified(), fk.spec.name, err)
	}
	if err := proveAttachNode(ctx, tx, table); err != nil {
		return leafFKResult{}, err
	}
	res := leafFKResult{constraint: rep.Constraint, constraintOID: rep.ConstraintOID, action: leafFKAdded}
	if !rep.ParentAdded {
		res.action = leafFKFound
	}
	return res, nil
}

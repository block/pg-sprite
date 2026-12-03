package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// The index step on a table to attach that is itself partitioned. The
// attach pairs each index of the parent with a valid partitioned index of
// the table of the same definition; with none, it builds the parent's index
// across the table's whole tree under ACCESS EXCLUSIVE. The step gives the
// table that partitioned index first, while writes go on, through the
// partitioned index build run on the table itself: its index is created ON
// ONLY under the derived name, each leaf's index is built concurrently, each
// level is attached bottom up, and the build returns once the table's index
// is valid. A rerun resumes the build from the index an earlier run left
// under the derived name.

// pairedPartitionedKey reports the partitioned table's index the pairing
// gives a parent's PRIMARY KEY or UNIQUE constraint, one backing a
// constraint of its own. The step does not build such a key on a
// partitioned table, so one the pairing gives nothing is refused, typed,
// before anything is built for it.
func pairedPartitionedKey(pi parentIndex, table partitionNode, paired uint32, names map[uint32]string) (attachIndexResult, error) {
	if paired == 0 {
		return attachIndexResult{}, fmt.Errorf("%w: %s is partitioned, and the step does not give it the key constraint %s",
			errAttachIndexUnsupported, table.qualified(), pi.constraint)
	}
	return attachIndexResult{parentIndex: pi.facts.name, action: attachIndexFound, index: names[paired], indexOID: paired}, nil
}

// ensureAttachPartitionedIndex gives the partitioned table the partitioned
// index a parent index that backs no constraint, and that the pairing gives
// no index of the table, needs at the attach. The partitioned index build's
// own refusals apply to the table's tree: a foreign table or an unfinished
// detach below it, a unique index that does not cover a partition key of a
// partitioned table in the tree, and a relation under a derived name that
// is not the index the build would create. The build reports to tracker on
// runStep, which may be nil and 0.
func ensureAttachPartitionedIndex(ctx context.Context, pool *pgxpool.Pool, pi parentIndex, table partitionNode, b ConcurrentBudget,
	tracker *progress.Tracker, runStep int) (attachIndexResult, error) {
	name := derivedPartitionIndexName(pi.facts.name, table.oid)
	createSQL, err := statement.PartitionIndex(pi.facts.def, table.schema, table.name, name, statement.PartitionIndexOnly)
	if err != nil {
		return attachIndexResult{}, fmt.Errorf("make the index statement for %s: %w", table.qualified(), err)
	}
	req := partitionedIndexRequest{schema: table.schema, table: table.name, index: name, unique: pi.facts.unique}
	if req.unique {
		if req.keyElements, err = statement.IndexKeyElements(createSQL); err != nil {
			return attachIndexResult{}, fmt.Errorf("read the key columns of index %s: %w", qualifiedName(table.schema, name), err)
		}
	}
	// INV: ST-7 — the build resolves the table by name and keys every step
	// on the OID it resolved. The reads before and after it prove the name
	// is still the table the run resolved, a partitioned table and a
	// partition of nothing, and the step's last read pairs only that
	// table's indexes.
	prove := func() error {
		return briefTx{pool: pool}.read(ctx, "prove "+table.qualified(), func(ctx context.Context, q querier) error {
			return proveNodeIn(ctx, q, table)
		})
	}
	if err := prove(); err != nil {
		return attachIndexResult{}, err
	}
	rep, err := runPartitionedIndex(ctx, pool, req, createSQL, b, tracker, runStep)
	if err != nil {
		return attachIndexResult{}, fmt.Errorf("build the partitioned index of %s: %w", table.qualified(), err)
	}
	if err := prove(); err != nil {
		return attachIndexResult{}, err
	}
	action := attachIndexBuilt
	if !rep.ParentCreated && len(rep.Worked) == 0 {
		action = attachIndexFound
	}
	return attachIndexResult{parentIndex: pi.facts.name, action: action, index: name, indexOID: rep.IndexOID}, nil
}

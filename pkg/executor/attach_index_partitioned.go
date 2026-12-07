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
//
// A parent's PRIMARY KEY or UNIQUE constraint needs a key constraint of the
// table, and the step runs the partitioned key build on the table for it
// the same way (ensureAttachPartitionedKey).

// ensureAttachPartitionedKey gives the partitioned table the key constraint
// a parent's PRIMARY KEY or UNIQUE constraint adopts at the attach. A key of
// the table the pairing already gives it is taken as it stands. Otherwise
// the partitioned key build runs on the table itself, under the derived
// name: each leaf's unique index is built concurrently and given the
// constraint, and the table's own ADD CONSTRAINT adopts them in one brief
// transaction that builds nothing. The build's own refusals apply to the
// table's tree, and a key the build cannot give (attachKeySpec) is refused
// before anything is built. The build reports to tracker on runStep, which
// may be nil and 0. An attach abandoned after this step leaves the key on
// the table and on every leaf, each with its unique index, under the
// derived names; a rerun takes them as they stand.
func ensureAttachPartitionedKey(ctx context.Context, pool *pgxpool.Pool, tx briefTx, pi parentIndex, table partitionNode,
	paired uint32, names map[uint32]string, b ConcurrentBudget, tracker *progress.Tracker, runStep int) (attachIndexResult, error) {
	if paired != 0 {
		return attachIndexResult{parentIndex: pi.facts.name, action: attachIndexFound, index: names[paired], indexOID: paired}, nil
	}
	spec, err := attachKeySpec(ctx, tx, pi, table)
	if err != nil {
		return attachIndexResult{}, err
	}
	spec.name = derivedPartitionIndexName(pi.constraint, table.oid)
	// INV: ST-7 — as for the partitioned index build: the build resolves
	// the table by name, refuses a name that no longer resolves to
	// table.oid, and keys every step on that OID, and the reads around it
	// prove the name is still the table the run resolved.
	if err := proveAttachNode(ctx, tx, table); err != nil {
		return attachIndexResult{}, err
	}
	req := partitionedKeyRequest{schema: table.schema, table: table.name, spec: spec, tableOID: table.oid}
	rep, err := runPartitionedKey(ctx, pool, req, b, tracker, runStep)
	if err != nil {
		return attachIndexResult{}, fmt.Errorf("build the key of %s for the parent's %s: %w", table.qualified(), pi.constraint, err)
	}
	var indexOID uint32
	err = tx.read(ctx, "read the key constraint of "+table.qualified(), func(ctx context.Context, q querier) error {
		if err := proveNodeIn(ctx, q, table); err != nil {
			return err
		}
		return q.QueryRow(ctx, attachKeyIndexSQL, rep.ConstraintOID, table.oid).Scan(&indexOID)
	})
	if err != nil {
		return attachIndexResult{}, fmt.Errorf("read the key constraint %s of %s: %w", spec.name, table.qualified(), err)
	}
	action := attachIndexKeyed
	if !rep.ParentAdded {
		action = attachIndexFound
	}
	return attachIndexResult{parentIndex: pi.facts.name, action: action, index: spec.name, indexOID: indexOID}, nil
}

// attachKeyIndexSQL reads the index of the table's key constraint. Every
// relation and operator is pg_catalog-qualified (CO-9).
const attachKeyIndexSQL = `SELECT k.conindid
	  FROM pg_catalog.pg_constraint k
	 WHERE k.oid OPERATOR(pg_catalog.=) $1
	   AND k.conrelid OPERATOR(pg_catalog.=) $2`

// proveAttachNode proves, in a read of its own, that the table is still the
// one the run resolved.
func proveAttachNode(ctx context.Context, tx briefTx, table partitionNode) error {
	return tx.read(ctx, "prove "+table.qualified(), func(ctx context.Context, q querier) error {
		return proveNodeIn(ctx, q, table)
	})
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
	req := partitionedIndexRequest{schema: table.schema, table: table.name, index: name, unique: pi.facts.unique, tableOID: table.oid}
	if req.unique {
		if req.keyElements, err = statement.IndexKeyElements(createSQL); err != nil {
			return attachIndexResult{}, fmt.Errorf("read the key columns of index %s: %w", qualifiedName(table.schema, name), err)
		}
	}
	// INV: ST-7 — the build resolves the table by name, refuses a name that
	// no longer resolves to table.oid, and keys every step on that OID. The
	// reads before and after it prove the name is still the table the run
	// resolved, a partitioned table and a partition of nothing, and the
	// step's last read pairs only that table's indexes.
	if err := proveAttachNode(ctx, briefTx{pool: pool}, table); err != nil {
		return attachIndexResult{}, err
	}
	rep, err := runPartitionedIndex(ctx, pool, req, createSQL, b, tracker, runStep)
	if err != nil {
		return attachIndexResult{}, fmt.Errorf("build the partitioned index of %s: %w", table.qualified(), err)
	}
	if err := proveAttachNode(ctx, briefTx{pool: pool}, table); err != nil {
		return attachIndexResult{}, err
	}
	action := attachIndexBuilt
	if !rep.ParentCreated && len(rep.Worked) == 0 {
		action = attachIndexFound
	}
	return attachIndexResult{parentIndex: pi.facts.name, action: action, index: name, indexOID: rep.IndexOID}, nil
}

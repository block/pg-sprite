package executor

import (
	"context"
	"fmt"
	"maps"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// The already-detached check of a concurrent detach. A detach the client
// stopped waiting for can still finish on the server, and an earlier run
// may have finished it, so a rerun can find the partition already a table
// of its own. PostgreSQL then fails the statement with SQLSTATE 42P01, the
// same code it gives a name that resolves to nothing, so the code cannot
// tell the two apart; the step reads the catalog before it runs instead.
//
// The catalog keeps no record of a finished detach: the partition's
// pg_inherits row and bound are gone, and the CHECK constraint a concurrent
// detach may add is indistinguishable from one a user wrote. What remains
// is the shape every partition has: a table, not a partition of anything,
// with exactly the columns of the table it was detached from. A table of
// the same name that never was a partition but has those same columns
// passes the same check; the step then runs nothing, which leaves the
// catalog as a detach would, since the table is not a partition of the
// parent either way.

// detachedAlready reports whether the partition the step names is already
// a table of its own with the parent's columns, so the step has nothing to
// detach. A name that resolves to nothing, to the parent itself, to a
// relation that is not a table, to a partition of any table, or to a table
// whose columns differ from the parent's is left for the statement to run
// and PostgreSQL to report. Every read runs in one read-only REPEATABLE
// READ transaction, so all of them see one snapshot of the catalog: an
// ATTACH PARTITION that commits between them cannot make an attached
// partition read as a table of its own.
func (t detachTarget) detachedAlready(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	if t.finalizeSQL == "" {
		return false, nil
	}
	if t.partitionOID == t.parentOID {
		return false, nil
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, fmt.Errorf("begin the already-detached read of %s: %w", t.partition, err)
	}
	defer func() {
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	standalone, err := t.standaloneTable(ctx, tx)
	if err != nil {
		return false, err
	}
	if !standalone {
		return false, nil
	}
	return t.hasParentColumns(ctx, tx)
}

// standaloneTable reports whether the partition resolves to a plain or
// partitioned table that is not a partition of any table. A detach-pending
// partition is still a partition, so it is not standalone.
func (t detachTarget) standaloneTable(ctx context.Context, q querier) (bool, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	const query = `
		SELECT c.relkind::pg_catalog.text, c.relispartition
		  FROM pg_catalog.pg_class c
		 WHERE c.oid OPERATOR(pg_catalog.=) $1`
	var relkind string
	var partition bool
	if err := q.QueryRow(ctx, query, t.partitionOID).Scan(&relkind, &partition); err != nil {
		return false, fmt.Errorf("read whether %s is a table of its own: %w", t.partition, err)
	}
	if partition {
		return false, nil
	}
	return relkind == "r" || relkind == "p", nil
}

// hasParentColumns reports whether the partition has exactly the parent's
// live columns, by name, type with its modifier, and collation: the columns
// PostgreSQL requires a partition to have, and keeps on a detached one.
func (t detachTarget) hasParentColumns(ctx context.Context, q querier) (bool, error) {
	_, parent, err := readAttachColumns(ctx, q, t.parentOID)
	if err != nil {
		return false, err
	}
	_, partition, err := readAttachColumns(ctx, q, t.partitionOID)
	if err != nil {
		return false, err
	}
	return maps.Equal(parent, partition), nil
}

// detachEnd is how a concurrent detach step ended without an error.
type detachEnd int

const (
	// detachRan: the step's statement detached the partition.
	detachRan detachEnd = iota
	// detachFinishedPending: DETACH PARTITION ... FINALIZE ended a detach an
	// earlier run or an earlier attempt of the step left pending.
	detachFinishedPending
	// detachFoundDetached: the partition was already a table of its own, and
	// nothing ran.
	detachFoundDetached
)

package executor

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// PreviewDetachPartition is a dry run's reading of what the DETACH
// PARTITION ... CONCURRENTLY step sql finds when it starts on the table
// schema.table: the catalog reads the step makes before it runs anything,
// made read-only and under no lock, the partition resolved on a session
// whose search_path is schema with b as its budgets, as the step resolves
// it. For a partition left detach-pending it returns the DETACH PARTITION
// ... FINALIZE the step runs in place of sql. While another partition of
// the table is detach-pending it returns the step's
// ErrPartitionDetachPending. It returns "" when the step would run sql, when
// the partition is already a table of its own with the table's columns, so
// the step runs nothing, and for any sql that is not a concurrent detach.
// The step reads the catalog again when it runs; that reading is the one
// that decides. pool must come from pkg/dbconn.
func PreviewDetachPartition(ctx context.Context, pool *pgxpool.Pool, schema, table, sql string, b Budget) (string, error) {
	st, err := statement.ParseOne(sql)
	if err != nil {
		return "", err
	}
	concurrent, err := isConcurrentDetach(st)
	if err != nil || !concurrent {
		return "", err
	}
	// Only a concurrent detach takes a session, so only its budget is
	// checked here; the run checks every step's.
	if err := b.validate(); err != nil {
		return "", err
	}
	target, start, err := inspectDetach(ctx, pool, schema, table, st, b)
	if err != nil {
		return "", err
	}
	if start != detachFinishedPending {
		return "", nil
	}
	return target.finalizeSQL, nil
}

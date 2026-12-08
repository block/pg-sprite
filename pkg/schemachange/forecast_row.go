package schemachange

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// ForecastRowRefusal is a dry run's reading, without the table's lock, of
// two refusals a [Runner] makes from schema.table's checkpoint row once it
// holds the lock, so a dry run can end where the run would:
//
//   - under opts.Restart, a cutover row whose swap the catalog shows
//     committed is refused with CauseRestartSwapCommitted, since a restart
//     cannot discard a run that has already put its shape live;
//   - under opts.ReplaceDone, a done row whose retained source still stands
//     under its old name is refused with CauseResumeTerminal, since
//     replacing the row would leave that rollback window without a row.
//
// It returns the same *RefusalError the Runner returns, or nil when
// neither applies. The row-level outcomes a run decides itself — no row,
// no store, a store an older engine shaped, a row in another format or an
// unknown phase — forecast nothing. Any other failed read is returned. The
// Runner reads the row and the catalog again under its lock and decides
// from what it finds then.
//
// It forecasts only those two. A restart's other refusals from the row are
// left to the Runner: a row naming a slot that is not the table's own
// (resume-row-mismatch), and a cutover row whose swap the catalog does not
// call committed or not swapped — still deciding, or a relation the proof
// does not describe — which swapCommitted reports as not committed. So a
// nil result does not promise that a restart over such a row starts.
func ForecastRowRefusal(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, schema, table string, opts RunOptions) error {
	if !opts.Restart && !opts.ReplaceDone {
		return nil
	}
	cp, found, err := inspectRow(ctx, store, schema, table)
	if err != nil || !found {
		return err
	}
	switch {
	case opts.Restart && cp.Phase == checkpoint.PhaseCutover:
		committed, err := swapCommitted(ctx, pool, cp)
		if err != nil {
			return err
		}
		if committed {
			return swapCommittedRestartRefusal(cp)
		}
	case opts.ReplaceDone && cp.Phase == checkpoint.PhaseDone:
		old := OldName(schema, table)
		held, err := relationNamed(ctx, pool, schema, old)
		if err != nil {
			return err
		}
		if held {
			return retainedSourceRefusal(cp, old)
		}
	}
	return nil
}

// relationNamed reports whether any relation in schema bears name, in one
// bounded read-only transaction on the pool that takes no table lock.
func relationNamed(ctx context.Context, pool *pgxpool.Pool, schema, name string) (bool, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, fmt.Errorf("begin relation lookup for %s.%s: %w", schema, name, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	_, found, err := lookupRelation(ctx, tx, schema, name)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit relation lookup for %s.%s: %w", schema, name, err)
	}
	return found, nil
}

package cli

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// cutoverRowHold stops a copy-and-swap run of schema.orders right after
// its swap commits: from the run's cutover save, a second session holds
// the run's checkpoint row FOR UPDATE, so the swap commits and the done
// save times out on the row, leaving it in cutover with the new shape
// live.
type cutoverRowHold struct {
	tx pgx.Tx
}

// hook is the run's checkpoint hook: at the cutover save it takes the row
// lock on a session of pool and keeps it until release.
func (h *cutoverRowHold) hook(ctx context.Context, pool *pgxpool.Pool, schema string, cp checkpoint.Checkpoint) error {
	if cp.Phase != checkpoint.PhaseCutover {
		return nil
	}
	tx, err := pool.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	h.tx = tx
	// Only this run's row: the checkpoint table is shared with every
	// other test on the server, whose saves would time out on it too.
	_, err = tx.Exec(ctx, `
		SELECT 1
		FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
			AND table_name = 'orders'
		FOR UPDATE`, schema)
	return err
}

// release ends the session holding the row, once the run has stopped.
func (h *cutoverRowHold) release(t *testing.T) {
	t.Helper()
	require.NotNil(t, h.tx, "the run reached its cutover save")
	require.NoError(t, h.tx.Rollback(t.Context()))
}

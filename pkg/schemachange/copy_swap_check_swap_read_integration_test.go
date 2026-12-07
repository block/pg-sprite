package schemachange_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// swapInFlightSQL is a fragment only the swap outcome read's first
// statement carries: its count of other backends holding either relation
// ACCESS EXCLUSIVE.
const swapInFlightSQL = `l.mode OPERATOR(pg_catalog.=) 'AccessExclusiveLock'`

// terminateWait is how long pg_terminate_backend waits for the terminated
// backend to exit, and the deadline on the query that asks for it, so a
// backend that does not exit fails the test there rather than at the
// package timeout.
const terminateWait = 10 * time.Second

// Both tests here use a run with no replication slot. The swap outcome read
// does not depend on whether the run decoded WAL, so a run that blocked
// writes pins it for both modes; finishing a live run's committed swap is
// covered in pkg/migrate (copy_swap_live_swapped_integration_test.go).

// The resume measure reads a cutover row's swap outcome from the catalog
// before it decides what the run is asked for. A read that fails there
// is returned, never read as "not committed": the preflight then does not
// finish, and nothing is written. Here the session making the read is
// terminated, with pg_terminate_backend, as the read's first statement is
// sent, after a run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// committed its swap and died before its done save. A measure that
// swallowed the failure would fall back to a resume that still copies,
// and the one-byte volume would refuse it for disk instead of failing.
// The run's state is untouched, and once the session is healthy the same
// preflight admits finishing the swap.
func TestCheckCopySwapReturnsASwapOutcomeReadThatFails(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.commitSwapByHand(t, `ALTER TABLE %s.orders DROP COLUMN note`)
	kill := &terminateAtStatement{fragment: swapInFlightSQL, killer: f.pool}
	cfg := f.cfg
	cfg.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error {
		cc.Tracer = kill
		return nil
	}
	faulty, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(faulty.Close)

	env := preflight.CopySwapEnvironment{FreeDiskBytes: tightVolume}
	_, err = schemachange.CheckCopySwap(t.Context(), faulty, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.True(t, kill.fired(), "the swap outcome read was sent")
	require.NoError(t, kill.err(), "the read's session was terminated")
	require.Error(t, err, "the failed read is returned")
	_, refusedForDisk := errors.AsType[*preflight.CopySwapEnvironmentError](err)
	assert.False(t, refusedForDisk, "the preflight stopped at the failed read, before any disk check: %v", err)
	assert.Empty(t, schemachange.RefusalCauseOf(err), "a failed read is not a refusal: %v", err)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error is returned: %v", err)
	assert.Equal(t, "57P01", pgErr.Code, "admin_shutdown: the read's session was terminated")

	row := f.inspectRow(t, "orders")
	assert.Equal(t, checkpoint.PhaseCutover, row.Phase, "the failed preflight wrote nothing")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the retained source still stands")
	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders", env, schemachange.CopySwapResume)
	require.NoError(t, err, "on a healthy session the same preflight admits finishing the swap")
}

// A cutover row whose shadow proof does not decode proves no committed
// swap, so the resume measure does not report one: the row is measured as
// a resume that still copies, and a one-byte volume refuses it for disk
// rather than admitting it as a run that only finishes a swap. With room
// on the volume the preflight admits it and the run itself refuses the row
// as resume-row-mismatch, writing nothing. The swap of
//
//	ALTER TABLE orders DROP COLUMN note
//
// did commit; the proof is replaced by a JSON string afterwards.
func TestCheckCopySwapDoesNotAdmitARowWhoseProofDoesNotDecodeAsFinishingASwap(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	const alter = `ALTER TABLE %s.orders DROP COLUMN note`
	s := f.commitSwapByHand(t, alter)
	_, err := f.pool.Exec(t.Context(), `
		UPDATE pgsprite.pgsprite_checkpoint
		SET shadow_proof = '"not a shadow proof"'::jsonb
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)

	held, err := schemachange.MeasureResumeHeld(t.Context(), f.pool, f.store, f.copySwapShape(t), false)
	require.NoError(t, err)
	assert.False(t, held.SwapCommitted, "a proof that does not decode proves no committed swap")

	_, err = schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders",
		preflight.CopySwapEnvironment{FreeDiskBytes: tightVolume}, schemachange.CopySwapResume)
	envErr, ok := errors.AsType[*preflight.CopySwapEnvironmentError](err)
	require.True(t, ok, "the row is asked for a copy's headroom, not admitted as finishing a swap: %v", err)
	assert.Equal(t, preflight.CopySwapCauseDiskHeadroom, envErr.Cause)

	target, err := schemachange.CheckCopySwap(t.Context(), f.pool, f.store, f.schema, "orders",
		preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}, schemachange.CopySwapResume)
	require.NoError(t, err)
	require.False(t, target.FinishesCommittedSwap())
	_, err = f.runner(t, schemachange.RunOptions{}).Run(t.Context(), f.pool, target, f.alter(t, alter))
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseResumeRowMismatch, schemachange.RefusalCauseOf(err))
	assert.Equal(t, checkpoint.PhaseCutover, f.inspectRow(t, "orders").Phase, "the refused run wrote nothing")
	assert.Equal(t, s.built.ShadowOID(), f.relationOID(t, "orders"), "the swapped-in table stands")
	assert.True(t, f.relationExists(t, schemachange.OldName(f.schema, "orders")), "the refused run dropped nothing")
}

// terminateAtStatement is a pgx query tracer that terminates its own
// connection's backend, once, as the first statement containing fragment
// is about to be sent, so that statement meets a session the server has
// ended. killer is a pool on the same server that issues the termination
// and waits for the backend to exit.
type terminateAtStatement struct {
	fragment string
	killer   *pgxpool.Pool

	once    sync.Once
	mu      sync.Mutex
	done    bool
	killErr error
}

func (k *terminateAtStatement) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, k.fragment) {
		return ctx
	}
	k.once.Do(func() {
		var terminated bool
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*terminateWait)
		defer cancel()
		err := k.killer.QueryRow(killCtx,
			`SELECT pg_terminate_backend($1, $2)`, conn.PgConn().PID(), terminateWait.Milliseconds()).Scan(&terminated)
		if err == nil && !terminated {
			err = errors.New("pg_terminate_backend reported the backend still running")
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		k.done = true
		k.killErr = err
	})
	return ctx
}

func (k *terminateAtStatement) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (k *terminateAtStatement) fired() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.done
}

func (k *terminateAtStatement) err() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.killErr
}

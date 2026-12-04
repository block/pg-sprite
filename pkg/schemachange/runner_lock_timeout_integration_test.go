package schemachange_test

import (
	"context"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The tests here carry a Runner through every path that opens a
// transaction on the table, its shadow, or the retained source — the
// shadow build, the write fence going on and coming off, the cutover
// gate, the old table's settling, a restart, a discard, and a discard of
// a dropped table — with a one-second lock timeout, on a pool that
// records the lock_timeout each transaction sets for itself. Every one
// must be the run's second: a step handed Options{} sets the three-second
// default instead, and would wait three times as long as the operator
// allowed behind a conflicting lock.

// runLockTimeout is the lock timeout every run here is given, as
// migrate's CopySwapOptions.LockTimeout hands it to each step.
const runLockTimeout = time.Second

// lockTimeoutOptions is opts with runLockTimeout on every step, as
// migrate's copy-and-swap route sets it.
func lockTimeoutOptions(opts schemachange.RunOptions) schemachange.RunOptions {
	steps := schemachange.Options{LockTimeout: runLockTimeout}
	opts.Shadow = steps
	opts.Copier.LockTimeout = runLockTimeout
	opts.Checksum.LockTimeout = runLockTimeout
	opts.Applier = applier.Options{LockTimeout: runLockTimeout}
	opts.Cutover.Options = steps
	return opts
}

// lockBudgetRecorder is a pgx query tracer that records the lock_timeout
// every transaction sent through its connections sets with SET LOCAL,
// and which function set it.
type lockBudgetRecorder struct {
	mu      sync.Mutex
	budgets []lockBudget
}

// lockBudget is one transaction's lock_timeout, in milliseconds as sent.
type lockBudget struct {
	millis string
	step   string
}

func (r *lockBudgetRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	rest, ok := strings.CutPrefix(data.SQL, "SET LOCAL lock_timeout = ")
	if !ok {
		return ctx
	}
	millis, _, _ := strings.Cut(rest, ";")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.budgets = append(r.budgets, lockBudget{millis: strings.TrimSpace(millis), step: budgetSetter()})
	return ctx
}

func (r *lockBudgetRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// budgetSetter names the engine function the budget was set for: the
// nearest caller outside pgx, this tracer, and the set* helpers that send
// the budget, so a failure names the step that dropped the run's timeout.
func budgetSetter() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		name := frame.Function[strings.LastIndex(frame.Function, "/")+1:]
		pkg, fn, _ := strings.Cut(name, ".")
		if _, method, ok := strings.Cut(fn, ")."); ok {
			fn = method
		}
		engine := strings.HasPrefix(frame.Function, "github.com/block/pg-sprite/pkg/") && !strings.HasSuffix(pkg, "_test")
		if engine && !strings.HasPrefix(fn, "set") {
			return name
		}
		if !more {
			return "unknown"
		}
	}
}

// assertEveryBudgetIsTheRuns checks that each of steps set a budget, so a
// step that stops setting its own lock_timeout fails rather than falling
// back to the pool's, and that every budget recorded is runLockTimeout.
func (r *lockBudgetRecorder) assertEveryBudgetIsTheRuns(t *testing.T, steps ...string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	want := strconv.FormatInt(runLockTimeout.Milliseconds(), 10)
	for _, b := range r.budgets {
		seen[b.step] = true
		assert.Equal(t, want, b.millis, "the lock_timeout %s set is the run's", b.step)
	}
	for _, step := range steps {
		assert.True(t, seen[step], "no transaction of %s set a lock_timeout; the steps that did: %v", step, slices.Sorted(maps.Keys(seen)))
	}
}

// recordingPool is a pool over cfg's database whose connections record
// their transactions' lock budgets in the returned recorder.
func recordingPool(t *testing.T, cfg dbconn.Config) (*pgxpool.Pool, *lockBudgetRecorder) {
	t.Helper()
	recorder := &lockBudgetRecorder{}
	cfg.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error {
		cc.Tracer = recorder
		return nil
	}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, recorder
}

// A quiesced run takes the run's lock timeout at every step from a fresh
// start to its rollback window:
//
//	ALTER TABLE orders DROP COLUMN note
//
// runs once with a first save that fails, so the shadow it built and the
// fence it installed are taken back; twice under a restart that stops in
// verifying, once with no row to discard and once with the stopped run's
// row; once more to resume that row to done under KeepOld, which takes
// the fence off the retained source; and last under ReplaceDone, which
// refuses the done row while the retained source stands.
func TestRunnerQuiescedStepsTakeTheRunsLockTimeout(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	pool, recorder := recordingPool(t, f.cfg)
	f.pool = pool

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failingStore, err := checkpoint.NewStore(f.pool, checkpoint.Options{Clock: &cancelClock{cancel: cancel}})
	require.NoError(t, err)
	r, err := schemachange.NewRunner(f.cfg, failingStore, f.runOptions(lockTimeoutOptions(schemachange.RunOptions{})))
	require.NoError(t, err)
	_, err = r.Run(runCtx, f.pool, f.prove(t, "orders"), f.alter(t, restartAlter))
	require.ErrorIs(t, err, context.Canceled, "the first save failed, and the shadow and fence were taken back")
	require.False(t, f.relationExists(t, schemachange.ShadowName(f.schema, "orders")))

	for range 2 {
		stop := &stopAfter{phase: checkpoint.PhaseVerifying}
		_, err = f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{Restart: true, AfterCheckpoint: stop.hook}))
		require.ErrorIs(t, err, errStopHere)
	}

	result, err := f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{KeepOld: true}))
	require.NoError(t, err)
	require.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	require.False(t, f.hasFence(t, schemachange.OldName(f.schema, "orders")), "the fence came off the retained source")

	_, err = f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{ReplaceDone: true}))
	require.Error(t, err)
	require.Equal(t, schemachange.CauseResumeTerminal, schemachange.RefusalCauseOf(err), "the retained source still stands")

	recorder.assertEveryBudgetIsTheRuns(t,
		"schemachange.buildShadow",
		"schemachange.inspectShadow",
		"schemachange.installWriteFence",
		"schemachange.dropShadow",
		"schemachange.dropWriteFence",
		"copier.(*Copier).readBounded",
		"copier.(*Copier).guard",
		"checksum.(*Verifier).guard",
		"schemachange.analyzeShadow",
		"schemachange.gateCutover",
		"schemachange.swapInTx",
		"schemachange.relationBearsName",
	)
}

// A cutover row whose swap committed takes the run's lock timeout both
// where a restart reads the catalog to refuse it and where a plain run
// reads it, finds the swap, and drops the old table. The preflight's read
// of the same row sets no lock_timeout of its own: it runs under the
// pool's session value, as the preflight's other reads do.
func TestRunnerCommittedSwapStepsTakeTheRunsLockTimeout(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	f.committedCutoverRow(t)
	shape := f.copySwapShape(t)
	pool, recorder := recordingPool(t, f.cfg)
	f.pool = pool

	held, err := schemachange.MeasureResumeHeld(t.Context(), f.pool, f.store, shape, false)
	require.NoError(t, err)
	require.True(t, held.SwapCommitted, "the preflight read the committed swap from the catalog")

	_, err = f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{Restart: true}))
	require.Error(t, err)
	require.Equal(t, schemachange.CauseRestartSwapCommitted, schemachange.RefusalCauseOf(err))

	result, err := f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{}))
	require.NoError(t, err)
	require.True(t, result.FinishedEarlierSwap)
	require.True(t, result.OldTableDropped)

	recorder.assertEveryBudgetIsTheRuns(t,
		"schemachange.inspectSwapped",
		"schemachange.dropOldTable",
	)
}

// Runner.Discard takes the run's lock timeout both for leftovers no row
// records — a shadow and a fence whose row was deleted — and for a
// stopped run's row with its shadow and fence.
func TestRunnerDiscardStepsTakeTheRunsLockTimeout(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	pool, recorder := recordingPool(t, f.cfg)
	f.pool = pool
	r, err := schemachange.NewRunner(f.cfg, f.store, lockTimeoutOptions(schemachange.RunOptions{}))
	require.NoError(t, err)

	stopInVerifying := func() checkpoint.Checkpoint {
		_, err := f.run(t, "orders", restartAlter, lockTimeoutOptions(schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook}))
		require.ErrorIs(t, err, errStopHere)
		return f.inspectRow(t, "orders")
	}

	row := stopInVerifying()
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	require.NoError(t, f.store.Delete(t.Context(), lock, f.schema, "orders", row.Identity()))
	require.NoError(t, lock.Release(t.Context()))
	discarded, err := r.Discard(t.Context(), f.pool, shape)
	require.NoError(t, err)
	require.True(t, discarded.WriteFence, "the unrecorded fence came off")

	stopInVerifying()
	discarded, err = r.Discard(t.Context(), f.pool, shape)
	require.NoError(t, err)
	require.Equal(t, checkpoint.PhaseVerifying, discarded.RowPhase)
	require.True(t, discarded.WriteFence, "the recorded fence came off")

	recorder.assertEveryBudgetIsTheRuns(t,
		"schemachange.(*Runner).findRelationLeftovers",
		"schemachange.dropShadow",
		"schemachange.dropWriteFence",
	)
}

// Runner.DiscardGone takes the run's lock timeout where it reads what a
// stopped run left of a table since dropped, and where it drops the
// shadow the row records.
func TestRunnerDiscardGoneStepsTakeTheRunsLockTimeout(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	_, err := f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	pool, recorder := recordingPool(t, f.cfg)
	r, err := schemachange.NewRunner(f.cfg, f.store, lockTimeoutOptions(schemachange.RunOptions{}))
	require.NoError(t, err)

	discarded, err := r.DiscardGone(t.Context(), pool, gone)
	require.NoError(t, err)
	require.Equal(t, schemachange.ShadowName(f.schema, "orders"), discarded.Shadow)

	recorder.assertEveryBudgetIsTheRuns(t,
		"schemachange.(*Runner).findGoneRelations",
		"schemachange.dropRecordedShadowTx",
	)
}

// A live run takes the run's lock timeout where it builds its shadow,
// where a first save that fails drops that shadow again, where it flushes
// the changes a writer makes during the copy and the catch-up, and at its
// cutover gate.
func TestRunnerLiveStepsTakeTheRunsLockTimeout(t *testing.T) {
	const seeded = 2500
	f := newDecodingFixture(t, seeded)
	pool, recorder := recordingPool(t, f.cfg)
	f.pool = pool

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failingStore, err := checkpoint.NewStore(f.pool, checkpoint.Options{Clock: &cancelClock{cancel: cancel}})
	require.NoError(t, err)
	r, err := schemachange.NewRunner(f.cfg, failingStore, liveRunOptions(lockTimeoutOptions(schemachange.RunOptions{})))
	require.NoError(t, err)
	_, err = r.Run(runCtx, f.pool, f.target, f.liveStatement(t))
	require.ErrorIs(t, err, context.Canceled, "the first save failed, and the slot and shadow were taken back")

	w := f.startWriter(t, seeded, liveWriterInterval)
	var writes int
	result, err := f.runLive(t, lockTimeoutOptions(schemachange.RunOptions{AfterCheckpoint: untilVerifying(t, w, &writes, nil)}))
	require.NoError(t, err)
	require.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
	require.Positive(t, writes, "the source was written while the run was in progress")

	recorder.assertEveryBudgetIsTheRuns(t,
		"schemachange.buildShadow",
		"schemachange.dropShadow",
		"copier.(*Copier).guard",
		"applier.(*Flusher).guard",
		"checksum.(*Verifier).guard",
		"schemachange.gateCutover",
		"schemachange.swapInTx",
	)
}

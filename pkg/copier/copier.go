package copier

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
)

// DefaultWorkers is the number of chunks copied concurrently when Options
// leaves Workers zero.
const DefaultWorkers = 4

var (
	// ErrInvalidOptions reports copier options that cannot bound the copy: a
	// negative worker count, a timeout below PostgreSQL's one-millisecond
	// resolution, which the server would read as no timeout at all, a
	// collision attempt count below one, a negative collision backoff, or a
	// pace that names a mark with no backlog to judge it by or the reverse.
	ErrInvalidOptions = errors.New("invalid copier options")
	// ErrAlreadyRun reports a second Run on the same Copier; a Copier drives
	// one copy and is then only a record of where it stopped.
	ErrAlreadyRun = errors.New("copier has already run")
)

// Options bounds the copy. Zero values take the defaults: DefaultWorkers
// workers, the dbconn session timeouts for every chunk transaction, the
// ChunkerOptions defaults, DefaultCollisionAttempts attempts spaced by
// DefaultCollisionBackoff, the wall clock, and no pacing.
type Options struct {
	// Workers is the number of chunk transactions in flight at once. The
	// pool's connection limit bounds it from above.
	Workers int
	// LockTimeout bounds every lock wait inside a chunk transaction.
	LockTimeout time.Duration
	// StatementTimeout bounds every statement inside a chunk transaction.
	StatementTimeout time.Duration
	// Chunker sizes the chunks.
	Chunker ChunkerOptions
	// CollisionAttempts is the number of passes a chunk whose insert the
	// server refused on a unique index or an exclusion constraint is given
	// before the copy stops with that refusal: the refused insert, then one
	// pass that commits every row of the chunk but those whose values other
	// shadow rows hold, then passes over only the rows held off. Each pass
	// reads the source afresh, so a value a source change moved between
	// keys lands once the applier has flushed the move's other half into
	// the shadow. On a shadow with a DEFERRABLE unique or exclusion
	// constraint, which cannot be copied around, the passes after the first
	// rerun the refused insert over the whole chunk. A pass the server
	// rolls back to break a deadlock with another shadow writer spends one
	// attempt from the same budget, after waiting up to the server's
	// deadlock_timeout to be chosen.
	CollisionAttempts int
	// CollisionBackoff is the wait before a collided chunk's first pass over
	// the rows it held off; each later wait is one backoff longer. The pass
	// that commits the rest of the chunk waits for nothing.
	CollisionBackoff time.Duration
	// Clock times each chunk for the chunker's chunk-time throttling
	// feedback (docs/copy-and-swap-design.md#d12--throttle-by-chunk-time-and-slot-lag).
	// Its first reading comes at the start of the first chunk, after the
	// resume clear and the first claim; tests hook that reading to place a
	// concurrent shadow writer (testutil.ShadowPin), so a clock reading
	// added earlier in Run moves every such test's writer ahead of the clear.
	Clock progress.Clock
	// Pace holds the workers back before a chunk while a backlog the
	// caller measures is over a mark; the zero Pace paces nothing.
	Pace Pace
	// Tracker, when set, is told the copy's work for the lifetime of Run: the
	// copier is its progress.WorkSource from before the first chunk until
	// just before Run returns. The caller owns the tracker's steps; the
	// copier only fills the current step's counters.
	Tracker *progress.Tracker
}

func (o Options) withDefaults() Options {
	if o.Workers == 0 {
		o.Workers = DefaultWorkers
	}
	if o.LockTimeout == 0 {
		o.LockTimeout = dbconn.DefaultLockTimeout
	}
	if o.StatementTimeout == 0 {
		o.StatementTimeout = dbconn.DefaultStatementTimeout
	}
	if o.CollisionAttempts == 0 {
		o.CollisionAttempts = DefaultCollisionAttempts
	}
	if o.CollisionBackoff == 0 {
		o.CollisionBackoff = DefaultCollisionBackoff
	}
	if o.Clock == nil {
		o.Clock = progress.WallClock{}
	}
	o.Pace = o.Pace.withDefaults()
	return o
}

// Validate refuses options that cannot bound a copy, with the defaults
// applied as NewCopier applies them: the copier's own fields with
// ErrInvalidOptions and its Chunker's with ErrInvalidChunkerOptions.
// NewCopier runs the same check when the copy starts; Validate lets a
// caller that holds the options long before then refuse them up front,
// before anything is built or fenced (ST-6).
func (o Options) Validate() error {
	if err := o.withDefaults().validate(); err != nil {
		return err
	}
	return o.Chunker.withDefaults().validate()
}

// validate runs after withDefaults, so every field is set.
func (o Options) validate() error {
	if o.Workers < 1 {
		return fmt.Errorf("%w: workers %d is below one", ErrInvalidOptions, o.Workers)
	}
	for _, timeout := range []struct {
		name  string
		value time.Duration
	}{{"lock timeout", o.LockTimeout}, {"statement timeout", o.StatementTimeout}} {
		if timeout.value < time.Millisecond {
			// INV: LK-2
			return fmt.Errorf("%w: %s %s is below PostgreSQL's one-millisecond resolution; use zero for the default", ErrInvalidOptions, timeout.name, timeout.value)
		}
	}
	if o.CollisionAttempts < 1 {
		return fmt.Errorf("%w: collision attempts %d is below one; use zero for the default", ErrInvalidOptions, o.CollisionAttempts)
	}
	if o.CollisionBackoff < 0 {
		return fmt.Errorf("%w: collision backoff %s is negative; use zero for the default", ErrInvalidOptions, o.CollisionBackoff)
	}
	return o.Pace.validate()
}

// Copier copies a proven source table into its built shadow, chunk by chunk,
// with several workers, never overwriting a shadow row (CO-4). It runs only
// under the table's lock session and reports its progress as a Position the
// applier can judge captured changes against.
type Copier struct {
	target  preflight.CopySwapTarget
	shadow  Shadow
	lock    *dbconn.TableLockSession
	chunker *Chunker
	opts    Options
	// sql is the one insert statement every chunk runs, frozen at
	// construction so no worker builds SQL, and searchPath the SET LOCAL
	// its transaction runs first so the statement resolves as it should.
	// skipSQL and keysSQL are the statements a chunk whose insert collided
	// runs instead: over its range, committing around the rows held off,
	// then over the held-off keys alone.
	sql        string
	skipSQL    string
	keysSQL    string
	searchPath string
	// clearSQL removes one batch of shadow rows above the resume watermark.
	clearSQL string

	// claimMu is held from cutting a chunk to registering it, so chunks are
	// registered in the order they were cut. It is the only lock held
	// across the chunker's boundary query; Position never waits on it.
	claimMu sync.Mutex
	// mu guards the ledger, the run flag, and the work fields.
	mu     sync.Mutex
	ledger *ledger
	ran    bool
	// db is the caller's pool while Run is in progress; Work measures the
	// two tables over it and finds it nil at any other time.
	db *pgxpool.Pool
	// rowsTotal is the source's catalog row count read once at the start of
	// Run.
	rowsTotal uint64
	// collisions counts chunk attempts the server refused on a unique index
	// or an exclusion constraint; Collisions reads it from any goroutine.
	collisions atomic.Int64
	// paceWaits, paceExpired, and paceWaited count what Options.Pace held
	// back, the last in nanoseconds; Paced reads them from any goroutine.
	paceWaits   atomic.Int64
	paceExpired atomic.Int64
	paceWaited  atomic.Int64
	// paceReleased is set when a pace wait runs out and cleared by the next
	// reading at or below the mark; while it is set no worker waits.
	paceReleased atomic.Bool
}

// NewCopier prepares a copy of target into shadow that resumes after from
// (or covers the whole key space when from is the zero watermark). It refuses
// a proof, shadow, or lock session that does not describe this table, and
// options that cannot bound the copy.
func NewCopier(target preflight.CopySwapTarget, shadow Shadow, lock *dbconn.TableLockSession, from Watermark, opts Options) (*Copier, error) {
	// INV: ST-6
	if target.Table() == "" {
		return nil, refuse(CauseProofEmpty, nil, "copy-and-swap target proof is empty")
	}
	if err := checkShadow(target, shadow); err != nil {
		return nil, err
	}
	if err := requireTableLock(lock, target); err != nil {
		return nil, err
	}
	opts = opts.withDefaults()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	chunker, err := newChunker(target, shadow.SourceTable(), from, opts.Chunker)
	if err != nil {
		return nil, err
	}
	return &Copier{
		target:     target,
		shadow:     shadow,
		lock:       lock,
		chunker:    chunker,
		opts:       opts,
		sql:        copySQL(target, shadow),
		skipSQL:    copySkipSQL(target, shadow),
		keysSQL:    copyKeysSQL(target, shadow),
		searchPath: copySearchPath(shadow),
		clearSQL:   clearAboveSQL(target, shadow),
		ledger:     newLedger(from),
	}, nil
}

// requireTableLock refuses to copy without the per-table lock that keeps a
// second engine instance off the same table: the session must exist, carry
// a populated proof for the proven table, and not have reported loss.
func requireTableLock(lock *dbconn.TableLockSession, target preflight.CopySwapTarget) error {
	// INV: LK-1
	if lock == nil {
		return refuse(CauseLockUnproven, nil, "copy requires a table lock session")
	}
	held := lock.Lock()
	if held.Table() == "" {
		return refuse(CauseLockUnproven, nil, "table lock proof is empty")
	}
	if held.Schema() != target.Schema() || held.Table() != target.Table() {
		return refuse(CauseLockUnproven, nil, "table lock is for %s.%s, proof is for %s.%s", held.Schema(), held.Table(), target.Schema(), target.Table())
	}
	if err := lock.Err(); err != nil {
		return refuse(CauseLockLost, []error{dbconn.ErrTableLockLost, err}, "table lock was lost before the copy")
	}
	return nil
}

// Position snapshots the copier's progress under one lock acquisition. It is
// safe to call from any goroutine while Run is in progress.
func (c *Copier) Position() Position {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ledger.position()
}

// Run copies every chunk after the resume watermark and returns once the
// whole key space has landed, or once the first failure or cancellation has
// stopped every worker. A resumed copy first clears the shadow above the
// watermark, so every key above it is genuinely uncut (CO-4). Run returns
// only after every worker has exited, so the copier holds no chunk
// transaction when it does (LK-3) and a caller that then checkpoints
// Position().Watermark records only committed work; a chunk whose
// transaction did not commit stays in Position().InFlight. Every chunk
// transaction runs under the lock session's Bind context, so losing the
// table lock cancels the statements in flight and Run reports the loss.
// While it runs the copier is the tracker's work source (Options.Tracker),
// and it has stopped being one by the time Run returns.
//
// A cut or a copy that ends at the chunk's lock_timeout — the source was
// held by a stronger lock for longer than Options.LockTimeout — returns
// the server's error wrapped, and dbconn.Retryable identifies it. The
// copier is single-use, but Position is resumable as it stands: a new
// Copier from Position().Watermark clears the shadow above the watermark
// and continues, so a caller can back off and resume behind a busy table.
//
// A chunk whose insert the server refuses on a unique index or an
// exclusion constraint (SQLSTATE 23505 or 23P01) is given up to
// Options.CollisionAttempts passes: the value it collided on was moved
// between keys by a source change the applier has yet to flush. The next
// pass commits every row of the chunk but those whose values other shadow
// rows hold, and the chunk's Position entry then names those keys as
// Pending, so the applier writes the rest of the chunk while later passes,
// each after a wait, copy only the held-off rows once the flush has
// rewritten the rows holding their values. A collision no pass outlasts
// returns the server's error wrapped, the chunk in flight with its pending
// keys, and Collisions counts every pass that left a row held off. A pass
// the server rolls back to break a deadlock (SQLSTATE 40P01) — two shadow
// writers each waiting on a value the other holds — is treated as a
// collision: it committed nothing, so the chunk takes its next pass.
//
// Cancellation reaches the server as a closed connection, so a statement
// that was running keeps running until it finishes or hits the transaction's
// statement_timeout, and only then is its transaction rolled back; the
// server-side end of a cancelled chunk is bounded by that timeout, not by
// Run's return. A Run stopped by ctx returns an error that answers
// errors.Is for ctx.Err() (context.Canceled or context.DeadlineExceeded),
// and also for the cause when ctx was cancelled with one
// (context.WithCancelCause).
func (c *Copier) Run(ctx context.Context, pool *pgxpool.Pool) error {
	if err := c.start(); err != nil {
		return err
	}
	ctx, unbind := c.lock.Bind(ctx)
	defer unbind()
	if err := c.measureRowsTotal(ctx, pool); err != nil {
		return c.finish(err)
	}
	stopReporting := c.report(pool)
	defer stopReporting()
	if err := c.clearAbove(ctx, pool, c.Position().Watermark); err != nil {
		return c.finish(err)
	}
	workers, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	var wg sync.WaitGroup
	for range c.opts.Workers {
		wg.Go(func() {
			if err := c.work(workers, pool); err != nil {
				stop(err)
			}
		})
	}
	wg.Wait()
	// INV: LK-3
	return c.finish(stopReason(ctx, workers))
}

// stopReason is why the workers stopped: the first worker's error, or the
// caller's ending of ctx. A worker's error stands as it is, even when the
// caller cancelled after it, since that error is what stopped the copy.
func stopReason(ctx, workers context.Context) error {
	cause := context.Cause(workers)
	if ctx.Err() == nil {
		return cause
	}
	if !errors.Is(cause, context.Cause(ctx)) {
		return cause
	}
	return endedWith(ctx)
}

// endedWith is why an ended ctx ended. A caller that cancelled with a cause
// of its own (context.WithCancelCause) gets that cause wrapped together
// with ctx.Err(), so the error reads as the cause and as a cancellation
// (errors.Is(err, context.Canceled)) alike; a caller that cancelled
// plainly, or whose deadline passed, gets ctx.Err() as it stands, and so
// does a cause that already wraps it.
//
// It reads only that ctx ended, whoever ended it: a cancellation with a
// cause always reads as a stop. An owner that cancels a context it derived
// for this package because something failed must report that failure
// itself, as the table lock session's loss and the runner's capture and
// save failures are; otherwise the failure reads as the caller's stop.
func endedWith(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, ctx.Err()) {
		return cause
	}
	return fmt.Errorf("%w (%w)", cause, ctx.Err())
}

func (c *Copier) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ran {
		return fmt.Errorf("%w: %s.%s", ErrAlreadyRun, c.target.Schema(), c.target.Table())
	}
	c.ran = true
	return nil
}

// finish turns the reason the copy stopped into Run's result. A lost table
// lock outranks whatever statement error the cancelled context produced; a
// clean stop must have covered the key space with nothing left in flight.
func (c *Copier) finish(cause error) error {
	if lost := c.lock.Err(); lost != nil {
		// INV: LK-1
		return refuse(CauseLockLost, []error{dbconn.ErrTableLockLost, lost}, "table lock was lost during the copy")
	}
	if cause != nil {
		return cause
	}
	pos := c.Position()
	// INV: LK-3
	if len(pos.InFlight) != 0 {
		return refuse(CauseChunksInFlight, nil, "copy of %s.%s stopped with %d chunks in flight", c.target.Schema(), c.target.Table(), len(pos.InFlight))
	}
	// INV: CO-4
	if !pos.Watermark.Valid() || pos.Watermark.Value() != math.MaxInt64 {
		return refuse(CauseFrontierBroken, nil, "copy of %s.%s stopped without covering the key space", c.target.Schema(), c.target.Table())
	}
	return nil
}

// work is one worker's loop: wait while Options.Pace holds the copy back,
// claim a chunk, copy it in its own transaction
// (in further passes, around and then after a wait for the rows whose
// values collided with shadow rows the applier has yet to clear), land it,
// and tell the chunker how long the pass that committed the range took. It
// returns nil when the chunker has no chunk left and the first error
// otherwise; a cancelled context ends the loop with the context's error,
// which Run resolves to the cancellation's cause. A chunk whose copy failed
// is left in flight: it did not land, so its keys must not read as landed.
func (c *Copier) work(ctx context.Context, pool *pgxpool.Pool) error {
	for ctx.Err() == nil {
		if err := c.awaitPace(ctx); err != nil {
			return err
		}
		chunk, ok, err := c.claim(ctx, pool)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		inserted, took, err := c.copyUntilClear(ctx, pool, chunk)
		if err != nil {
			return err
		}
		if err := c.land(chunk, inserted); err != nil {
			return err
		}
		if err := c.chunker.Feedback(chunk, took); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// claim cuts the next chunk in a bounded transaction and registers it in
// flight before any worker reads it, so a Position taken at any later
// instant shows the chunk as in flight until it lands. Cutting and
// registering happen under one lock, so chunks are registered in the order
// they were cut and the ledger's frontier never runs ahead of an
// unregistered chunk.
func (c *Copier) claim(ctx context.Context, pool *pgxpool.Pool) (Chunk, bool, error) {
	c.claimMu.Lock()
	defer c.claimMu.Unlock()
	chunk, ok, err := c.cut(ctx, pool)
	if err != nil || !ok {
		return Chunk{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// INV: CO-4
	if !c.ledger.claim(chunk) {
		return Chunk{}, false, refuse(CauseFrontierBroken, nil, "claimed chunk [%d, %d] does not start at the cut frontier", chunk.Lower(), chunk.Upper())
	}
	return chunk, true, nil
}

func (c *Copier) land(chunk Chunk, inserted int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// INV: LK-3
	if !c.ledger.land(chunk, inserted) {
		return refuse(CauseChunksInFlight, nil, "landed chunk [%d, %d] was not in flight", chunk.Lower(), chunk.Upper())
	}
	return nil
}

// settle records that a chunk has committed inserted rows in all and still
// owes the rows under pending, so Position classifies its other keys as
// landed while the chunk stays in flight (CO-4).
func (c *Copier) settle(chunk Chunk, inserted int64, pending []int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// INV: CO-4
	if !c.ledger.settle(chunk, inserted, pending) {
		return refuse(CauseChunksInFlight, nil, "chunk [%d, %d] settled with %d rows pending was not in flight", chunk.Lower(), chunk.Upper(), len(pending))
	}
	return nil
}

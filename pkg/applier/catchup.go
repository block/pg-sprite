package applier

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/progress"
)

const (
	// DefaultCatchupInterval is how long a cycle gathers changes before it
	// drains and flushes what it holds when the stream is not busy enough
	// to fill it first.
	DefaultCatchupInterval = 250 * time.Millisecond
	// MaxCatchupInterval is the longest Interval a catch-up accepts: the
	// server's release interval. The Interval is credited to the retained
	// WAL's grace, so this bound keeps the grace within twice the release
	// interval; a cycle longer than the release interval would also make
	// the stream's confirmations, not the server's releases, the pace at
	// which the slot gives WAL back.
	MaxCatchupInterval = decode.RestartReleaseInterval
	// DefaultCatchupMaxChanges is how many changes a cycle adds before it
	// drains and flushes, whatever the interval says.
	DefaultCatchupMaxChanges = 10_000
	// DefaultDeadlockAttempts is how many flushes in a row the server may
	// roll back as a deadlock victim before the catch-up stops, when
	// CatchupOptions leaves DeadlockAttempts zero.
	DefaultDeadlockAttempts = 10
	// DefaultDeadlockBackoff is the wait before the first retry of a batch
	// the server rolled back as a deadlock victim, when CatchupOptions
	// leaves DeadlockBackoff zero. Each later wait is one backoff longer,
	// as the copier's collision passes wait, so the default attempts
	// together outlast a chunk's collision passes and the chunk pass on
	// the other side of the deadlock has time to commit or roll back.
	DefaultDeadlockBackoff = 250 * time.Millisecond
)

var (
	// ErrInvalidCatchupOptions reports catch-up options that cannot bound a
	// cycle.
	ErrInvalidCatchupOptions = errors.New("invalid catch-up options")
	// ErrCatchupAlreadyRun reports a second Run on a Catchup. A catch-up is
	// single-use: its stream, once failed, is not reopened here.
	ErrCatchupAlreadyRun = errors.New("catch-up has already run")
)

// PositionSource reports where the copy stands, so a Drain can judge every
// buffered key against it (CO-4). A running or finished *copier.Copier is
// one; its Position stays valid after Run returns, with every key landed
// and nothing in flight.
type PositionSource interface {
	Position() copier.Position
}

// CatchupOptions bounds a cycle. Zero values take the defaults.
type CatchupOptions struct {
	// Interval is the longest a cycle gathers changes before it drains and
	// flushes. It is also the longest a quiet stream goes between
	// confirmations, so the slot's retained WAL is released at this pace,
	// and it is part of the grace the retained WAL may stand over
	// SlotLagCeiling: a longer Interval lets the slot grow further past
	// the ceiling before the run ends. Zero takes DefaultCatchupInterval;
	// a value below one millisecond or above MaxCatchupInterval is
	// refused, so the grace stays bounded.
	Interval time.Duration
	// MaxChanges is the most changes a cycle adds before it drains and
	// flushes: the bound on a flush transaction's size on a busy stream.
	MaxChanges int
	// Clock times each cycle's interval.
	Clock progress.Clock
	// Tracker, when set, is told the catch-up's work for the lifetime of
	// Run: the catch-up is its progress.WorkSource from before the first
	// cycle until just before Run returns. The caller owns the tracker's
	// steps; the catch-up only fills the current step's counters. A tracker
	// polls one source at a time, so a catch-up that runs alongside the
	// copy is given no tracker, or one of its own: registering it on the
	// copier's tracker would hide the copier's counters, as registering the
	// copier on this one would hide the catch-up's.
	Tracker *progress.Tracker
	// SlotLagCeiling is the most WAL, in bytes, the stream's slot may hold
	// before Run ends with a *decode.SlotLagExceededError (D11, ST-3). It
	// bounds two measures: the WAL the stream has yet to confirm ends the
	// run on the first cycle that reads it over the ceiling, since that
	// lag is the stream's own; the WAL the slot retains on the volume,
	// which the server releases some time after the stream confirms it,
	// ends the run only once it has stayed over the ceiling for the
	// server's release interval plus one cycle, or at once on a cycle that
	// reads it past decode.RetainedWALHardMultiple times the ceiling. A busy
	// source's slot retains one to two release intervals of the cluster's
	// WAL while the stream keeps up, so a ceiling below a release interval
	// and a cycle of it, with margin, ends a healthy run. Zero takes
	// decode.DefaultSlotLagCeiling; a value below one byte is refused, so
	// the ceiling is always in force.
	SlotLagCeiling int64
	// DeadlockAttempts is how many flushes in a row the server may roll
	// back as a deadlock victim (ErrBatchDeadlocked) before Run ends with
	// that error. A deadlocked batch is requeued whole and flushed again
	// once DeadlockBackoff has passed; a retry that waits on the other
	// writer past the flush session's lock_timeout ends Run with the
	// server's lock-timeout error. A flush that commits, or is refused by a
	// constraint instead, resets the count. Each attempt waits up to the
	// server's deadlock_timeout to be chosen as the victim.
	DeadlockAttempts int
	// Logger receives a record when a cycle requeues its batch, so a
	// caller that does not poll Status sees the condition while it lasts;
	// nil discards them. A batch a constraint refused
	// (Status.BatchesDeferred) waits for the copy by design, so it logs at
	// Info and only as the run's count reaches 1, 2, 4, 8, and so on. A
	// flush the server rolled back as a deadlock victim
	// (Status.BatchesDeadlocked) logs at Warn every time. The records carry
	// schema, table, entries (the batch's size), and batches_deferred, or
	// batches_deadlocked with consecutive_deadlocks and deadlock_attempts;
	// never row data. pg-sprite migrate shows them on stderr only with
	// --debug.
	Logger *slog.Logger
	// DeadlockBackoff is the wait, on Clock, between a flush the server
	// rolled back as a deadlock victim and the first retry of its batch;
	// each later retry in the same run of deadlocks waits one backoff
	// longer than the one before, so the n-th retry waits n backoffs and
	// the longest wait is DeadlockAttempts-1 backoffs, and the waits of a
	// whole run of deadlocks add up to DeadlockAttempts*(DeadlockAttempts-1)/2
	// backoffs. A cycle reads the clock only after its Interval of reading
	// the stream, so every wait ends at the first cycle that ends after it:
	// a backoff below Interval does not bring the first retry any earlier.
	// The cycles while it waits still read, buffer, and confirm the stream,
	// as under a Pause, but neither drain nor flush, and Status.BackingOff
	// says so. Zero takes DefaultDeadlockBackoff; a negative value is
	// refused.
	DeadlockBackoff time.Duration
}

func (o CatchupOptions) withDefaults() CatchupOptions {
	if o.Interval == 0 {
		o.Interval = DefaultCatchupInterval
	}
	if o.MaxChanges == 0 {
		o.MaxChanges = DefaultCatchupMaxChanges
	}
	if o.Clock == nil {
		o.Clock = progress.WallClock{}
	}
	if o.SlotLagCeiling == 0 {
		o.SlotLagCeiling = decode.DefaultSlotLagCeiling
	}
	if o.DeadlockAttempts == 0 {
		o.DeadlockAttempts = DefaultDeadlockAttempts
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.DeadlockBackoff == 0 {
		o.DeadlockBackoff = DefaultDeadlockBackoff
	}
	return o
}

// validate runs after withDefaults, so every field is set.
func (o CatchupOptions) validate() error {
	if o.Interval < time.Millisecond {
		return fmt.Errorf("%w: interval %s is below one millisecond; use zero for the default", ErrInvalidCatchupOptions, o.Interval)
	}
	if o.Interval > MaxCatchupInterval {
		return fmt.Errorf("%w: interval %s is above the %s maximum, which bounds the slot lag grace; use a value up to %s, or zero for the %s default",
			ErrInvalidCatchupOptions, o.Interval, MaxCatchupInterval, MaxCatchupInterval, DefaultCatchupInterval)
	}
	if o.MaxChanges < 1 {
		return fmt.Errorf("%w: max changes %d is below one", ErrInvalidCatchupOptions, o.MaxChanges)
	}
	if o.SlotLagCeiling < 1 {
		return fmt.Errorf("%w: slot lag ceiling %d is below one byte; use zero for the default", ErrInvalidCatchupOptions, o.SlotLagCeiling)
	}
	if o.DeadlockAttempts < 1 {
		return fmt.Errorf("%w: deadlock attempts %d is below one; use zero for the default", ErrInvalidCatchupOptions, o.DeadlockAttempts)
	}
	if o.DeadlockBackoff < 0 {
		return fmt.Errorf("%w: deadlock backoff %s is negative; use zero for the default", ErrInvalidCatchupOptions, o.DeadlockBackoff)
	}
	return nil
}

// slotLagGrace is how long the slot's retained WAL may stand over the
// ceiling while the server releases what the stream confirmed: a release
// waits for the server's next running-transactions record and then for
// the cycle that confirms past it. On a busy source a release moves the
// slot only to the record before, so it leaves the slot holding a release
// interval and a cycle of writes: a ceiling that holds that much is back
// within at every release, and the grace outlasts each stretch over it in
// between; a lower ceiling stays crossed through every release and ends
// the run once the grace has passed.
func slotLagGrace(o CatchupOptions) time.Duration {
	return decode.RestartReleaseInterval + o.Interval
}

// Status is one consistent snapshot of a catch-up as of the end of its last
// completed cycle: the stream's positions and what the buffer and the
// flushes have done with the changes, all recorded together, and whether a
// Pause holds the flushes now.
type Status struct {
	// Delivered is the stream's delivered position: every transaction that
	// committed at or below it has been added to the buffer or discarded.
	Delivered decode.LSN
	// Confirmed is the position last reported to the server as applied,
	// which is where a restarted stream resumes from.
	Confirmed decode.LSN
	// WALEnd is the server's write position, pg_current_wal_lsn() read on
	// the pool after the last cycle's confirmation; zero until a cycle has
	// run. It is measured there rather than taken from the stream: a
	// walsender's keepalive carries its send position, how far it has
	// decoded, which stays small exactly while a backlog is undecoded.
	WALEnd decode.LSN
	// Buffered is the number of keys the buffer holds after the last cycle:
	// entries deferred behind an in-flight chunk or held for a completion.
	Buffered int
	// Deferred is the number of entries the last drain left waiting for an
	// in-flight chunk, or for a batch a constraint refused (ErrBatchDeferred)
	// or the server rolled back as a deadlock victim (ErrBatchDeadlocked).
	Deferred int
	// Held is the number of images buffered until the stream passes a read
	// the flush made: a completion read for a moved image, or a presence
	// check that found an unmoved image's shadow row absent. A nonzero value
	// is normal for the cycle or two a hold lasts.
	Held int
	// Invisible is the number of entries the last drain left waiting for
	// the source to show their transaction visible: a commit the stream
	// delivered that the server was still flushing or waiting on a
	// synchronous standby for. A nonzero value is normal for a cycle;
	// one that persists means the source's commits are not completing.
	Invisible int
	// Applied is the number of images and delete markers committed flushes
	// have written to the shadow.
	Applied uint64
	// Discarded is the number of entries drains dropped because their keys
	// were uncut: the copier's own read sees those changes (CO-4).
	Discarded uint64
	// Fallbacks is the number of flushes that applied their batch whole-row
	// after a unique index or exclusion constraint refused the column-wise
	// writes (CO-6).
	Fallbacks uint64
	// BatchesDeferred is the number of batches a constraint refused even
	// whole-row, requeued for a later drain (CO-6).
	BatchesDeferred uint64
	// BatchesDeadlocked is the number of batches whose flush the server
	// rolled back as a deadlock victim and requeued for a cycle after its
	// backoff (CatchupOptions.DeadlockBackoff). A nonzero value is normal
	// while the copy and the catch-up write the shadow together; a run of
	// them that reaches DeadlockAttempts ends Run, and that last victim is
	// reported in Run's error, not counted here.
	BatchesDeadlocked uint64
	// FlushesHeld is set while a Pause holds the flushes off the shadow,
	// from Pause's return until its resume, and not while a cycle's own
	// flush runs. Unlike the fields above it is not a cycle's record: it
	// moves the moment the hold is taken or given back. Under the hold Lag
	// grows and Applied stands still on purpose, so a caller watching for
	// a stalled catch-up reads FlushesHeld and BackingOff first.
	FlushesHeld bool
	// BackingOff is set when the last cycle waited out a deadlocked batch's
	// backoff (CatchupOptions.DeadlockBackoff) instead of draining and
	// flushing. As under a Pause, Lag grows and Applied stands still while
	// it is set, and the requeued entries stay in Buffered and Deferred.
	BackingOff bool
}

// Lag is how far the confirmed position trails the server's write position
// as the last cycle measured it, in WAL bytes; zero until a cycle has run,
// or once the confirmation has caught it.
func (s Status) Lag() uint64 {
	if s.WALEnd <= s.Confirmed {
		return 0
	}
	return uint64(s.WALEnd - s.Confirmed)
}

// Catchup owns the stream's consumer loop: it reads the stream into a
// Buffer, drains the buffer against the copier's Position, flushes each
// drained Batch through the Flusher, and confirms to the server what the
// shadow durably holds. One Catchup serves one stream for the lifetime of
// Run; the stream, the flusher, and the buffer are used from Run's goroutine
// alone, and Status, Work, and Pause are safe to call from any other.
type Catchup struct {
	stream  *decode.Stream
	flusher *Flusher
	// positions judges a plain table's keys, leaves a partition tree's;
	// exactly one is set.
	positions PositionSource
	leaves    TreePositionSource
	buffer    *Buffer
	opts      CatchupOptions
	// flushes is the flush gate: its one token is held by the cycle while
	// it flushes and by a Pause until its resume, so a Pause returns only
	// once no flush is in flight and a cycle under a Pause skips its flush.
	flushes chan struct{}
	// deadlocks is how many flushes in a row the server has rolled back as
	// a deadlock victim, judged against opts.DeadlockAttempts; a flush that
	// ends any other way resets it. Run's goroutine alone touches it.
	deadlocks int
	// retryAt is when, on opts.Clock, the batch of the last flush the
	// server rolled back as a deadlock victim may be flushed again; no
	// cycle drains or flushes before it. Run's goroutine alone touches it.
	retryAt time.Time
	// slotLag judges each cycle's reading of the slot against the ceiling.
	// Run's goroutine alone touches it.
	slotLag *decode.SlotLagWatch

	mu     sync.Mutex
	status Status
	ran    bool
}

// NewCatchup prepares a catch-up that reads stream, judges keys against
// positions, and flushes through flusher. It refuses options that cannot
// bound a cycle, and a flusher for a partition tree, whose changes are
// judged leaf by leaf (NewTreeCatchup).
func NewCatchup(stream *decode.Stream, flusher *Flusher, positions PositionSource, opts CatchupOptions) (*Catchup, error) {
	if err := requireStreamAndFlusher(stream, flusher); err != nil {
		return nil, err
	}
	if positions == nil {
		return nil, fmt.Errorf("%w (CO-4): catch-up requires the copier's position", ErrInvariantViolation)
	}
	// INV: CO-4 — one position cannot judge a tree's keys, which its leaves
	// copy one at a time.
	if flusher.target.Tree() {
		return nil, fmt.Errorf("%w (CO-4): catch-up on the partition tree %s.%s requires its leaves' positions, not one", ErrInvariantViolation, flusher.target.Schema(), flusher.target.Table())
	}
	c, err := newCatchup(stream, flusher, opts)
	if err != nil {
		return nil, err
	}
	c.positions = positions
	return c, nil
}

// requireStreamAndFlusher refuses a catch-up without an open stream or a
// flusher.
func requireStreamAndFlusher(stream *decode.Stream, flusher *Flusher) error {
	if stream == nil {
		return fmt.Errorf("%w (ST-4): catch-up requires an open stream", ErrInvariantViolation)
	}
	if flusher == nil {
		return fmt.Errorf("%w (ST-6): catch-up requires a flusher", ErrInvariantViolation)
	}
	return nil
}

// newCatchup is the catch-up both constructors share, before the source of
// the copy's position is set.
func newCatchup(stream *decode.Stream, flusher *Flusher, opts CatchupOptions) (*Catchup, error) {
	opts = opts.withDefaults()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	slotLag, err := decode.NewSlotLagWatch(opts.SlotLagCeiling, slotLagGrace(opts))
	if err != nil {
		return nil, err
	}
	return &Catchup{
		stream:  stream,
		flusher: flusher,
		buffer:  NewBuffer(),
		opts:    opts,
		flushes: newFlushGate(),
		slotLag: slotLag,
		status:  Status{Delivered: stream.Delivered(), Confirmed: stream.Confirmed()},
	}, nil
}

// Status returns the catch-up as of the end of its last completed cycle.
func (c *Catchup) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Confirmed is the position the catch-up last confirmed to the server:
// every change to a landed key that committed at or below it is in the
// shadow. It is the checksum's ConfirmedSource for a live pass.
func (c *Catchup) Confirmed() decode.LSN {
	return c.Status().Confirmed
}

// Run consumes the stream in cycles until ctx ends or the stream, the buffer,
// or a flush fails. Each cycle gathers changes until MaxChanges are buffered
// or Interval has passed, takes the source's snapshot and then reads the
// copier's Position after the last Add — so a discarded uncut key's change
// is one the copier's read will see, and a change whose commit the source
// has not yet made visible waits for a later cycle (CO-4) — drains, flushes
// the batch, puts a refused batch (ErrBatchDeferred) or one the server
// rolled back as a deadlock victim (ErrBatchDeadlocked) back for a later
// cycle, or holds the images the flush did not write — those it completed
// and those whose shadow row it found absent — and then confirms the lowest of the
// stream's delivered position and the buffer's oldest pending position:
// everything below it is in the shadow or was discarded as uncut, so a stream
// reopened from it misses nothing (ST-4). An empty cycle on a quiet table
// still confirms, so the slot releases WAL while nothing changes. The cycle
// ends by reading the server's write position on pool, so Status.Lag measures
// the WAL the catch-up has yet to work through, not how far the walsender has
// decoded. A cycle under a Pause gathers and confirms but neither drains nor
// flushes, so the stream is read and answered for as long as the hold lasts
// and the buffer holds what arrives for the cycle after the resume. The
// cycles after a deadlocked flush do the same until its backoff has passed
// on CatchupOptions.Clock, each deadlock in a row waiting one
// CatchupOptions.DeadlockBackoff longer than the one before.
//
// Run never returns nil: a catch-up has no end of its own, so its owner
// stops it by ending ctx once the shadow is close enough to cut over, and
// Run returns the stop, wrapped, once the stream reports it. The stop
// answers errors.Is for ctx.Err() (context.Canceled or
// context.DeadlineExceeded), and also for the cause when ctx was cancelled
// with one (context.WithCancelCause). A stopped catch-up leaves the stream
// failed and the slot at the last confirmed position, which is where the
// next stream resumes. A cycle error that is not the stop itself travels
// with the stop, so a caller
// checks the failure sentinels — ErrInvariantViolation, ErrTableLockLost,
// ErrBatchDeferred, ErrBatchDeadlocked — before it reads the stop as clean.
// The whole run is bound to the table lock session, so losing the lock ends
// the cycle in flight, a flush or a quiet wait on the stream alike, and Run
// reports the loss as ErrTableLockLost under LK-1. A batch the shadow
// refuses once the copy has landed every key ends Run with
// ErrBatchDeferred: no chunk is left to change the outcome, so the schema
// change cannot converge. A flush the server rolls back as the deadlock
// victim CatchupOptions.DeadlockAttempts times in a row ends Run with
// ErrBatchDeadlocked, wrapping the server's error. While
// it runs the catch-up is the tracker's work source (CatchupOptions.Tracker),
// and it has stopped being one by the time Run returns.
func (c *Catchup) Run(ctx context.Context, pool *pgxpool.Pool) error {
	if err := c.start(); err != nil {
		return err
	}
	// INV: LK-1 — moving the confirmed position is work the lock protects.
	ctx, unbind := c.flusher.lock.Bind(ctx)
	defer unbind()
	stopReporting := c.report()
	defer stopReporting()
	for {
		if err := c.cycle(ctx, pool); err != nil {
			return c.finish(ctx, err)
		}
	}
}

func (c *Catchup) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ran {
		return fmt.Errorf("%w: %s.%s", ErrCatchupAlreadyRun, c.flusher.target.Schema(), c.flusher.target.Table())
	}
	c.ran = true
	return nil
}

// finish turns the error that ended a cycle into Run's result: a lost
// table lock outranks whatever the cancelled cycle reported, and a caller
// that ended ctx is told so.
func (c *Catchup) finish(ctx context.Context, err error) error {
	if lost := c.flusher.lockLost(); lost != nil {
		return lost
	}
	return stopped(ctx, c.flusher.target.Schema(), c.flusher.target.Table(), err)
}

// stopped reports a cycle error on an ended ctx as the caller's stop. A
// cycle error that is the stop itself — the stream's receive failing on
// the ended context — is folded into it; any other error raised in the
// same cycle travels with the stop, so a breach or a refusal that lands as
// the caller cancels is never read as a clean stop. On a live ctx the
// error is the cycle's own.
func stopped(ctx context.Context, schema, table string, err error) error {
	if ctx.Err() == nil {
		return err
	}
	stop := fmt.Errorf("catch-up on %s.%s stopped: %w", schema, table, endedWith(ctx))
	if errors.Is(err, ctx.Err()) {
		return stop
	}
	return fmt.Errorf("%w; the cycle it stopped in failed: %w", stop, err)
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

// cycle is one gather, drain, flush, and confirm. Its status is recorded
// once, at the end, so a poll never pairs this cycle's counters with the
// last cycle's positions.
func (c *Catchup) cycle(ctx context.Context, pool *pgxpool.Pool) error {
	if err := c.gather(ctx); err != nil {
		return err
	}
	c.buffer.Release(c.stream.Delivered())
	outcome, err := c.apply(ctx, pool)
	if err != nil {
		return err
	}
	// The confirmation reads the buffer after Requeue or Hold has put the
	// unapplied entries back; read before them, it would see an emptier
	// buffer and confirm past entries about to return to it (ST-4).
	if err := c.confirm(ctx); err != nil {
		return err
	}
	walEnd, err := c.measureWALEnd(ctx, pool)
	if err != nil {
		return err
	}
	c.logRequeue(outcome, c.record(outcome, walEnd))
	return c.checkSlot(ctx, pool)
}

// apply is the cycle's drain and flush, behind the flush gate: under a
// Pause it does neither, and the buffer keeps every entry for the first
// cycle after the resume. A flushed batch's refusal is requeued, or ends
// the catch-up when no chunk is left to resolve it; a batch the server
// rolled back as a deadlock victim is requeued for a cycle after its
// backoff, or ends the catch-up once that has happened DeadlockAttempts
// flushes in a row; and the images a flush completed but did not write are
// held. Until a deadlocked batch's backoff has passed it does neither, as
// under a Pause.
func (c *Catchup) apply(ctx context.Context, pool *pgxpool.Pool) (cycleOutcome, error) {
	if c.opts.Clock.Now().Before(c.retryAt) {
		return cycleOutcome{backingOff: true}, nil
	}
	if !c.tryFlushes() {
		return cycleOutcome{paused: true}, nil
	}
	defer c.releaseFlushes()
	// INV: CO-4 — the snapshot is taken, and then the position read, after
	// the last Add of this cycle: a transaction the snapshot shows visible
	// is visible to every chunk read the copier makes after the position.
	snap, err := c.snapshot(ctx, pool)
	if err != nil {
		return cycleOutcome{}, err
	}
	batch, landed, err := c.drain(snap)
	if err != nil {
		return cycleOutcome{}, err
	}
	result, err := c.flusher.Flush(ctx, pool, batch)
	outcome := cycleOutcome{batch: batch, result: result}
	switch {
	case errors.Is(err, ErrBatchDeferred) && landed:
		// INV: CO-6 — with every key landed and nothing in flight, the
		// shadow plus this batch is the source; a constraint that still
		// refuses it is one the source does not have.
		return cycleOutcome{}, fmt.Errorf("catch-up on %s.%s cannot converge, the copy has landed every key and no chunk is left to resolve the refusal: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	case errors.Is(err, ErrBatchDeferred):
		c.deadlocks = 0
		if err := c.buffer.Requeue(batch); err != nil {
			return cycleOutcome{}, err
		}
		outcome.deferred = true
	case errors.Is(err, ErrBatchDeadlocked):
		// INV: CO-4 — the rolled-back flush committed nothing, so the
		// whole batch goes back to the buffer and the confirmation stays
		// below it.
		if err := c.deadlockVictim(err); err != nil {
			return cycleOutcome{}, err
		}
		if err := c.buffer.Requeue(batch); err != nil {
			return cycleOutcome{}, err
		}
		outcome.deadlocked = true
	case err != nil:
		return cycleOutcome{}, err
	default:
		if len(batch.Entries) > 0 {
			c.deadlocks = 0
		}
		if err := c.buffer.Hold(result.Held); err != nil {
			return cycleOutcome{}, err
		}
	}
	return outcome, nil
}

// deadlockVictim counts one more flush the server rolled back as the
// deadlock victim, and returns the flush's error as the catch-up's once
// that has happened DeadlockAttempts flushes in a row: the flush is losing
// every round against the other shadow writer, and another cycle would
// hold the slot's WAL for nothing. Below the bound it returns nil and sets
// when the batch may be flushed again: the n-th deadlock in a row waits n
// backoffs, so each retry gives the other writer longer to finish than the
// one before, as the copier's collision passes do. The error says what to
// do: every rolled-back flush committed nothing, and the confirmed
// position never passed the requeued batch, so a run started again
// reopens the stream below it and flushes the same changes.
func (c *Catchup) deadlockVictim(err error) error {
	c.deadlocks++
	if c.deadlocks < c.opts.DeadlockAttempts {
		c.retryAt = c.opts.Clock.Now().Add(c.opts.DeadlockBackoff * time.Duration(c.deadlocks))
		return nil
	}
	return fmt.Errorf("catch-up on %s.%s ended: the copy and the catch-up kept writing the same unique values into the shadow at once, and the server rolled the catch-up's flush back to break the deadlock %d times in a row; "+
		"the rolled-back flushes left the shadow unchanged, and running the schema change again resumes it: %w",
		c.flusher.target.Schema(), c.flusher.target.Table(), c.deadlocks, err)
}

// snapshot takes the source's snapshot on pool for this cycle's drain, and
// skips the round trip when the buffer holds nothing to judge: the zero
// Snapshot then judges nothing.
func (c *Catchup) snapshot(ctx context.Context, pool *pgxpool.Pool) (Snapshot, error) {
	if c.buffer.Len() == 0 {
		return Snapshot{}, nil
	}
	snap, err := ReadSnapshot(ctx, pool)
	if err != nil {
		return Snapshot{}, fmt.Errorf("catch-up on %s.%s: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	return snap, nil
}

// checkSlot reads the stream's slot from the catalog after the cycle has
// confirmed and judges it against the ceiling: what the slot holds after
// this cycle's confirmation is what the next cycle will have to live with.
// A slot that is gone is reported as lost, since no stream can be reopened
// on it.
func (c *Catchup) checkSlot(ctx context.Context, pool *pgxpool.Pool) error {
	status, found, err := decode.InspectSlot(ctx, pool, c.stream.Slot())
	if err != nil {
		return fmt.Errorf("catch-up on %s.%s: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	// INV: ST-4 — a vanished slot is the lost state, not a successful read.
	if !found {
		return fmt.Errorf("catch-up on %s.%s: %w", c.flusher.target.Schema(), c.flusher.target.Table(),
			&decode.SlotLostError{Slot: c.stream.Slot()})
	}
	// INV: ST-3 — the ceiling is judged every cycle, fail closed.
	now := c.opts.Clock.Now()
	if err := c.slotLag.Judge(status, now); err != nil {
		err = recordDeadlocks(err, c.deadlocks, c.retryAt, now)
		return fmt.Errorf("catch-up on %s.%s: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	return nil
}

// drain reads the copy's position and drains the buffer against it: a plain
// table's one position, or every leaf's for a partition tree. It also
// reports whether that reading has every key landed and nothing in flight.
func (c *Catchup) drain(snap Snapshot) (Batch, bool, error) {
	if c.leaves == nil {
		pos := c.positions.Position()
		return c.buffer.Drain(pos, snap), copyLanded(pos), nil
	}
	leaves := c.leaves.LeafPositions()
	batch, err := c.buffer.DrainTree(leaves, snap)
	if err != nil {
		return Batch{}, false, fmt.Errorf("catch-up on %s.%s: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	return batch, treeLanded(leaves), nil
}

// copyLanded reports a copier position with every key landed and nothing
// in flight: the cut frontier is complete and no claimed chunk is unlanded.
func copyLanded(pos copier.Position) bool {
	return pos.Cut.Complete() && len(pos.InFlight) == 0
}

// cycleOutcome is what one cycle did with its drained batch, folded into
// the status once the cycle has confirmed.
type cycleOutcome struct {
	batch  Batch
	result Result
	// deferred is set when the flush refused the batch and it was requeued;
	// result is then empty.
	deferred bool
	// deadlocked is set when the server rolled the flush back as a deadlock
	// victim and the batch was requeued; result is then empty.
	deadlocked bool
	// paused is set when a Pause held the flushes, so the cycle neither
	// drained nor flushed; batch and result are then empty.
	paused bool
	// backingOff is set when the cycle ran inside a deadlocked batch's
	// backoff, so it neither drained nor flushed; batch and result are
	// then empty.
	backingOff bool
}

// gather adds changes to the buffer until MaxChanges have been added or
// Interval has passed since it started. A progress-only delivery counts
// towards neither; it moves the stream's positions, which the cycle's
// confirmation reads. Each change is buffered under the Delivered position
// it arrived with (Change.Delivered), the position the stream had reached
// before the change's own transaction: that is the position a confirmation
// may name while the change is unapplied, and what OldestPending returns.
func (c *Catchup) gather(ctx context.Context) error {
	deadline := c.opts.Clock.Now().Add(c.opts.Interval)
	for added := 0; added < c.opts.MaxChanges; {
		remaining := deadline.Sub(c.opts.Clock.Now())
		if remaining <= 0 {
			return nil
		}
		delivery, err := c.stream.Next(ctx, remaining)
		if err != nil {
			return err
		}
		if delivery.Change == nil {
			continue
		}
		if err := c.buffer.Add(*delivery.Change); err != nil {
			return err
		}
		added++
	}
	return nil
}

// confirm reports to the server the highest position every unapplied change
// still lies above: the stream's delivered position, or the buffer's oldest
// pending position when that is lower. A position already confirmed is not
// sent again.
func (c *Catchup) confirm(ctx context.Context) error {
	// INV: ST-4
	oldest, hasPending := c.buffer.OldestPending()
	bound := confirmBound(c.stream.Delivered(), oldest, hasPending)
	if bound <= c.stream.Confirmed() {
		return nil
	}
	return c.stream.Confirm(ctx, bound)
}

// confirmBound is the position a catch-up may confirm: delivered, lowered
// to the oldest pending position when the buffer holds one below it. The
// buffer's entries left it only through a committed flush or a discard, so
// everything the buffer no longer holds is accounted for below delivered.
func confirmBound(delivered decode.LSN, oldestPending decode.LSN, hasPending bool) decode.LSN {
	if hasPending && oldestPending < delivered {
		return oldestPending
	}
	return delivered
}

// walEndSQL reads the server's write position. It runs on the caller's
// pool, whatever its search_path, so the cast is spelled through
// pg_catalog as well as the function: a lookalike text type on the path
// would otherwise reshape the position the lag is measured against
// (CO-9).
//
// INV: CO-9
const walEndSQL = `SELECT pg_catalog.pg_current_wal_lsn()::pg_catalog.text`

// measureWALEnd reads the server's write position on pool: the far end of
// the lag. It runs after the cycle's confirmation, so the position it
// returns is never below the one confirmed.
func (c *Catchup) measureWALEnd(ctx context.Context, pool *pgxpool.Pool) (decode.LSN, error) {
	var text string
	if err := pool.QueryRow(ctx, walEndSQL).Scan(&text); err != nil {
		return 0, fmt.Errorf("catch-up on %s.%s: read the server's write position: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	walEnd, err := decode.ParseLSN(text)
	if err != nil {
		return 0, fmt.Errorf("catch-up on %s.%s: read the server's write position: %w", c.flusher.target.Schema(), c.flusher.target.Table(), err)
	}
	return walEnd, nil
}

// record folds a completed cycle into the status under one lock: what the
// flush did with the batch, what the buffer holds, and the positions the
// cycle confirmed and measured. A requeued batch's entries are back in the
// buffer, waiting as the drain's deferred ones do, so they count as
// deferred, whether a constraint refused the batch or the server rolled
// its flush back as a deadlock victim; a committed flush's images and
// deletes count as applied. A paused cycle drained nothing, so the last
// drain's count of deferred entries stands and only the buffer and the
// positions move. It returns the status as recorded.
func (c *Catchup) record(outcome cycleOutcome, walEnd decode.LSN) Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case outcome.paused:
		// Nothing was drained or flushed, so the flush counters stand.
	case outcome.backingOff:
		// Nothing was drained or flushed, so the flush counters stand.
	case outcome.deferred:
		c.recordRequeued(outcome.batch)
		c.status.BatchesDeferred++
	case outcome.deadlocked:
		c.recordRequeued(outcome.batch)
		c.status.BatchesDeadlocked++
	default:
		c.status.Discarded += uint64(outcome.batch.Discarded)
		c.status.Deferred = outcome.batch.Deferred
		c.status.Invisible = outcome.batch.Invisible
		c.status.Applied += uint64(outcome.result.Images + outcome.result.Deletes)
		if outcome.result.Fallback {
			c.status.Fallbacks++
		}
	}
	c.status.BackingOff = outcome.backingOff
	c.status.Buffered = c.buffer.Len()
	c.status.Held = c.buffer.Held()
	c.status.Delivered = c.stream.Delivered()
	c.status.Confirmed = c.stream.Confirmed()
	c.status.WALEnd = walEnd
	return c.status
}

// recordRequeued folds a drained batch that went back into the buffer
// unapplied into the status, under record's lock: its entries wait as the
// drain's deferred ones do.
func (c *Catchup) recordRequeued(batch Batch) {
	c.status.Discarded += uint64(batch.Discarded)
	c.status.Deferred = batch.Deferred + len(batch.Entries)
	c.status.Invisible = batch.Invisible
}

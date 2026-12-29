package applier

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/internal/chunksql"
	"github.com/block/pg-sprite/pkg/preflight"
)

var (
	// ErrInvalidOptions reports flusher options that cannot bound a flush: a
	// timeout below PostgreSQL's one-millisecond resolution, which the server
	// would read as no timeout at all.
	ErrInvalidOptions = errors.New("invalid flusher options")
	// ErrBatchDeferred reports a batch the flush could not apply because a
	// unique index or exclusion constraint refused it even after the
	// delete-all-then-insert-all fallback (CO-6): a surviving image collides
	// with a shadow row the batch does not name — a stale row whose own
	// deletion is buffered behind an in-flight chunk. The transaction was
	// rolled back and the shadow is as it was; the stream owner puts the
	// batch back with Buffer.Requeue and drains again once the copier has
	// moved.
	ErrBatchDeferred = errors.New("batch deferred: a unique index or exclusion constraint refused it")
	// ErrBatchDeadlocked reports a batch whose flush the server rolled back
	// to break a deadlock (SQLSTATE 40P01). The shadow's writers — the
	// copier's chunk passes and the flush — insert values under the same
	// unique indexes, so while source changes move values between keys the
	// two can each wait on a value the other's open transaction holds; the
	// server picks one to roll back, and this is the flush picked. The
	// transaction committed nothing and the shadow is as it was; the stream
	// owner puts the batch back with Buffer.Requeue and flushes it again
	// after a backoff (CatchupOptions.DeadlockBackoff). A retry that waits
	// on the other writer past the flush session's lock_timeout fails with
	// the server's lock-timeout error.
	ErrBatchDeadlocked = errors.New("batch deadlocked: the server rolled the flush back to break a deadlock")
)

const (
	// sqlstateUniqueViolation is the SQLSTATE a unique index raises when an
	// insert or update would duplicate one of its keys.
	sqlstateUniqueViolation = "23505"
	// sqlstateExclusionViolation is the SQLSTATE an exclusion constraint
	// raises when an insert or update would conflict with a row it already
	// admits; it refuses the same exchanges a unique index does.
	sqlstateExclusionViolation = "23P01"
	// sqlstateDeadlockDetected is the SQLSTATE the server raises when it
	// breaks a cycle of transactions waiting on each other by rolling this
	// one back.
	sqlstateDeadlockDetected = "40P01"
)

// Options bounds a flush. Zero values take the dbconn session timeout
// defaults.
type Options struct {
	// LockTimeout bounds every lock wait inside the flush transaction.
	LockTimeout time.Duration
	// StatementTimeout bounds every statement inside the flush transaction.
	StatementTimeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.LockTimeout == 0 {
		o.LockTimeout = dbconn.DefaultLockTimeout
	}
	if o.StatementTimeout == 0 {
		o.StatementTimeout = dbconn.DefaultStatementTimeout
	}
	return o
}

// validate runs after withDefaults, so every field is set.
func (o Options) validate() error {
	for _, timeout := range []struct {
		name  string
		value time.Duration
	}{{"lock timeout", o.LockTimeout}, {"statement timeout", o.StatementTimeout}} {
		if timeout.value < time.Millisecond {
			// INV: LK-2
			return fmt.Errorf("%w: %s %s is below PostgreSQL's one-millisecond resolution; use zero for the default", ErrInvalidOptions, timeout.name, timeout.value)
		}
	}
	return nil
}

// Result is what one Flush wrote, and what it read but did not write.
type Result struct {
	// Images is the number of row images written, by upsert or, under
	// Fallback, by whole-row insert.
	Images int
	// Deletes is the number of delete markers applied, counting the delete
	// written for each key in Skipped. Under Fallback every key in the
	// batch is deleted before the inserts; those deletes are not counted
	// here, only the markers.
	Deletes int
	// Completed is the number of images whose unchanged-TOAST markers the
	// fallback filled in from the shadow row under their own key before
	// writing them whole (CO-6, D13).
	Completed int
	// Held are the moved images the flush completed from the old key's
	// shadow row, or from the source row under Key, and did not write: the
	// row read can be newer than the stream, so the buffer takes each
	// completion only once the stream has passed its read position (D13).
	// The stream owner gives them to Buffer.Hold before its next Add. Also
	// held, with no completion, is a marker-bearing image of a row that did
	// not move whose shadow row is absent: the source can have deleted the
	// row before its chunk was read, with the DELETE still undelivered, so
	// the image waits for the stream to pass the check's position (D13).
	Held []HeldImage
	// Skipped are the keys of the moved images the flush wrote as a delete
	// because neither the old key's shadow row nor the source row under Key
	// could complete them: the source holds no row under the key, so the
	// shadow must not either, and the event that removed it arrives later
	// (D13).
	Skipped []int64
	// Fallback reports that a unique index or exclusion constraint refused
	// the column-wise writes and the batch was applied as
	// delete-all-then-insert-all (CO-6).
	Fallback bool
}

// Flusher writes drained batches into the shadow. Each Flush is one bounded
// read-write transaction under the table's lock session, guarded as the
// copier's chunk inserts are, that applies every entry of the batch once:
// a delete marker as a DELETE, an image as an upsert of its present columns
// (CO-5, CO-8), with the batch-wide fallback D13 decides when a unique
// index refuses the upserts (CO-6). A column the gated statement retyped
// with USING is written through that expression, as the copier copies it
// (D7), so the shadow holds the value the statement would have produced
// whichever path put it there. A Flusher keeps no state between flushes;
// the stream owner calls Flush from one goroutine, after Drain and before
// the next Add.
type Flusher struct {
	target preflight.CopySwapTarget
	shadow copier.Shadow
	lock   *dbconn.TableLockSession
	opts   Options
	// columns are the shadow's copy columns other than the primary key, in
	// source order: the columns an image may write. A decoded column the
	// shadow does not hold is ignored; the key is taken from Entry.Key.
	columns []string
	// searchPath is the transaction-local path every flush runs under: the
	// catalog alone when the shadow proof carries no conversions, else the
	// path the shadow build set, so the conversion expressions resolve as
	// they did when the gated statement ran (CO-9).
	searchPath string
}

// NewFlusher prepares flushes into shadow for the proven target. It refuses
// a proof, shadow, or lock session that does not describe this table, and
// options that cannot bound a flush. The shadow is checked as the copier
// checks it: the flusher writes into the relation the copier writes into
// and must refuse everything the copier would have.
func NewFlusher(target preflight.CopySwapTarget, shadow copier.Shadow, lock *dbconn.TableLockSession, opts Options) (*Flusher, error) {
	// INV: ST-6
	if target.Table() == "" {
		return nil, fmt.Errorf("%w (ST-6): copy-and-swap target proof is empty", ErrInvariantViolation)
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
	var columns []string
	for _, c := range shadow.CopyColumns() {
		if c != target.PKColumn() {
			columns = append(columns, c)
		}
	}
	searchPath := chunksql.SearchPath(shadow.Schema(), len(shadow.Conversions()) > 0)
	return &Flusher{target: target, shadow: shadow, lock: lock, opts: opts, columns: columns, searchPath: searchPath}, nil
}

// Flush applies one drained batch to the shadow in one transaction, or
// writes nothing. It first reads a completion for every image
// Batch.CompleteFirst names (D13): from the shadow row under its old key,
// locked, or from the source row under Key when the old key was reused or
// its shadow row is absent. Those images are not written; each comes back
// in Result.Held with its completion and the WAL position of the read, for
// Buffer.Hold, because the row read can be newer than the stream. An image
// neither row can complete is written as a delete of its key, which the
// source holds no row under, and named in Result.Skipped. The flush then
// applies the other entries: every delete marker first, then every image —
// one without markers upserts every column, one with markers updates its
// present columns and must find the key's row (CO-8). When a unique index
// or exclusion constraint refuses a write the flush rolls back to its
// savepoint, completes every image that still carries a marker from the
// shadow row under its key, deletes every key in the batch, and inserts
// every image whole (CO-6); a constraint that refuses that too means a
// collision with a row the batch does not name, and the flush returns
// ErrBatchDeferred with the shadow unchanged. A marker-bearing image of a row
// that did not move, whose shadow row is absent, is held without a
// completion, since the source can have deleted the row before its chunk was
// read; one that returns after the stream has passed that check, still
// absent, is an image the source could not have produced given the shadow,
// and is ErrInvariantViolation, with nothing committed. A flush the server
// rolls back as a deadlock victim, because it and the copier's open chunk
// each wait on a unique value the other holds, is ErrBatchDeadlocked with
// the shadow unchanged, for the stream owner to requeue and flush again
// after a backoff; a retry that waits on the other writer past the
// session's lock_timeout fails with the server's lock-timeout error. The
// transaction runs under the lock session's Bind context, so losing the
// table lock cancels the flush and it reports the loss. An empty batch is a
// no-op.
func (f *Flusher) Flush(ctx context.Context, pool *pgxpool.Pool, batch Batch) (Result, error) {
	if len(batch.Entries) == 0 {
		return Result{}, nil
	}
	ctx, unbind := f.lock.Bind(ctx)
	defer unbind()
	result, err := f.flush(ctx, pool, batch)
	if err != nil {
		return Result{}, f.lostOr(f.deadlockedOr(err))
	}
	if lost := f.lockLost(); lost != nil {
		return Result{}, lost
	}
	return result, nil
}

func (f *Flusher) flush(ctx context.Context, pool *pgxpool.Pool, batch Batch) (Result, error) {
	tx, err := f.begin(ctx, pool)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	result, err := f.apply(ctx, tx, batch)
	if err != nil {
		return Result{}, err
	}
	// The guard confirmed the conversions' resolution before the writes;
	// confirming it again after them, before the commit, rolls the batch
	// back when a catalog change committed in between (CO-9).
	if err := f.confirmResolution(ctx, tx); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Result{}, fmt.Errorf("commit flush into %s.%s: %w", f.shadow.Schema(), f.shadow.ShadowTable(), err)
	}
	return result, nil
}

// apply writes the batch inside tx, which the caller has guarded, and
// leaves it open for the caller to commit or roll back: the shadow's
// conversions read from the catalog, then the column-wise writes in their
// own savepoint, and the whole-row fallback when a constraint refuses them
// (CO-6). A constraint that refuses the fallback too is ErrBatchDeferred;
// the server has then aborted tx, and the caller rolls it back with
// nothing committed.
func (f *Flusher) apply(ctx context.Context, tx pgx.Tx, batch Batch) (Result, error) {
	conv, err := readConversions(ctx, tx, f.shadow)
	if err != nil {
		return Result{}, err
	}
	var result Result
	entries, err := f.completeMoved(ctx, tx, batch, &result)
	if err != nil {
		return Result{}, err
	}
	entries, err = f.holdAbsent(ctx, tx, entries, &result)
	if err != nil {
		return Result{}, err
	}
	// INV: CO-5, CO-6, CO-8
	if err := f.applyColumnWise(ctx, tx, entries, conv, &result); err != nil {
		if !constraintCollision(err) {
			return Result{}, err
		}
		result = Result{Held: result.Held, Skipped: result.Skipped, Fallback: true}
		if err := f.applyWholeRows(ctx, tx, entries, conv, &result); err != nil {
			if constraintCollision(err) {
				return Result{}, fmt.Errorf("%w: %s.%s: %w", ErrBatchDeferred, f.shadow.Schema(), f.shadow.ShadowTable(), err)
			}
			return Result{}, err
		}
	}
	return result, nil
}

// completeMoved reads a completion for every image Batch.CompleteFirst
// names and returns the entries to write: the batch's, with each named
// image taken out — held in the result with its completion, or replaced by
// a delete marker at its key when no row could complete it. An image whose
// OldKey was not reused reads the shadow row under OldKey, locked so the
// delete marker at that key, applied later in this transaction, cannot
// race it; when that row is absent, or the image is flagged OldKeyReused,
// it reads the source row under Key instead (D13). The batch's own entries
// are left as they are, so Requeue puts the image back uncompleted.
func (f *Flusher) completeMoved(ctx context.Context, tx pgx.Tx, batch Batch, result *Result) ([]Entry, error) {
	named := batch.CompleteFirst()
	if len(named) == 0 {
		return batch.Entries, nil
	}
	replace := make(map[int64]*Entry, len(named))
	for i := range named {
		e := &named[i]
		held, found, err := f.completeOne(ctx, tx, e)
		if err != nil {
			return nil, err
		}
		if found {
			result.Held = append(result.Held, held)
			replace[e.Key] = nil
			continue
		}
		result.Skipped = append(result.Skipped, e.Key)
		replace[e.Key] = &Entry{Key: e.Key, Kind: DeleteMarker, Partition: e.Partition, FirstLSN: e.FirstLSN, Xid: e.Xid}
	}
	entries := make([]Entry, 0, len(batch.Entries))
	for _, e := range batch.Entries {
		replacement, named := replace[e.Key]
		switch {
		case !named:
			entries = append(entries, e)
		case replacement != nil:
			entries = append(entries, *replacement)
		}
	}
	return entries, nil
}

// completeOne reads the completion for one named image, from the old key's
// shadow row when that can be the row's own, else from the source row under
// Key, and reports false when neither holds a row.
func (f *Flusher) completeOne(ctx context.Context, tx pgx.Tx, e *Entry) (HeldImage, bool, error) {
	if !e.OldKeyReused {
		c, found, err := f.completeFrom(ctx, tx, f.shadowRowSQL(e), *e.OldKey, e)
		if err != nil {
			return HeldImage{}, false, err
		}
		if found {
			return HeldImage{Entry: *e, Completed: c.columns, ReadLSN: c.readLSN}, true, nil
		}
	}
	c, found, err := f.completeFrom(ctx, tx, f.sourceRowSQL(e), e.Key, e)
	if err != nil {
		return HeldImage{}, false, err
	}
	if !found {
		return HeldImage{}, false, nil
	}
	return HeldImage{Entry: *e, Completed: c.columns, FromSource: true, ReadLSN: c.readLSN}, true, nil
}

// applyColumnWise writes the entries in a savepoint, every delete marker
// first and then every image, so a unique violation rolls the writes back
// and leaves the transaction usable for the fallback. Deletes first means
// a row that moved to a lower key, keeping a unique value, finds its old
// row gone before its upsert, which is always sound: no key holds both an
// image and a delete marker. A savepoint inside a pgx transaction is what
// Begin on it makes.
func (f *Flusher) applyColumnWise(ctx context.Context, tx pgx.Tx, entries []Entry, conv conversions, result *Result) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("save point before the column-wise flush: %w", err)
	}
	write := func(e *Entry) error {
		switch e.Kind {
		case DeleteMarker:
			result.Deletes++
			return f.deleteRow(ctx, sp, e.Key)
		case Image:
			result.Images++
			return f.writeImage(ctx, sp, e, conv)
		default:
			return fmt.Errorf("%w (CO-5): flush key %d: unknown entry kind %s", ErrInvariantViolation, e.Key, e.Kind)
		}
	}
	// The first pass applies the delete markers, the second everything else.
	for _, deletes := range []bool{true, false} {
		for i := range entries {
			e := &entries[i]
			if (e.Kind == DeleteMarker) != deletes {
				continue
			}
			if err := write(e); err != nil {
				if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
					return errors.Join(err, fmt.Errorf("roll back to the save point: %w", rollbackErr))
				}
				return err
			}
		}
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("release the save point after the column-wise flush: %w", err)
	}
	return nil
}

// writeImage upserts an image that is whole and updates one that still
// carries a marker: the marker stands for the value in the shadow row under
// the image's own key — a moved image was completed before this, and an
// image whose row was absent was held (holdAbsent) — so that row must exist,
// and an update that finds no row is the protocol error D13 names, not a row
// to invent (CO-8).
func (f *Flusher) writeImage(ctx context.Context, tx pgx.Tx, e *Entry, conv conversions) error {
	present, markers := f.split(e)
	if len(markers) == 0 {
		return f.upsertRow(ctx, tx, e.Key, present, conv)
	}
	found, err := f.updateRow(ctx, tx, e.Key, present, conv)
	if err != nil {
		return err
	}
	if !found {
		// INV: CO-8 — a defensive backstop: holdAbsent has already found the
		// row in this transaction, and nothing else deletes it.
		return fmt.Errorf("%w (CO-8): flush key %d: image omits %v and the shadow holds no row to keep them from", ErrInvariantViolation, e.Key, markers)
	}
	return nil
}

// applyWholeRows is the CO-6 fallback: complete every image that still carries
// a marker from the shadow row under its own key — the row of an image that
// did not move, which holdAbsent has already found present in this
// transaction, so the absent-row refusal below is a backstop that cannot fire
// — then delete every key in the batch and insert every image whole, so no row
// the batch names is left to collide with the inserts (D13). The deletes come
// after every completion read, and the reads lock their rows. A completion
// read from the shadow is already in the shadow's form and is inserted bare,
// not converted again. The entries are the flush's own copies, so completing
// them in place changes nothing the batch keeps.
func (f *Flusher) applyWholeRows(ctx context.Context, tx pgx.Tx, entries []Entry, conv conversions, result *Result) error {
	// INV: CO-6, CO-8
	keys := make([]int64, 0, len(entries))
	for i := range entries {
		e := &entries[i]
		keys = append(keys, e.Key)
		if e.Kind != Image || !e.HasMarker() {
			continue
		}
		c, found, err := f.completeFrom(ctx, tx, f.shadowRowSQL(e), e.Key, e)
		if err != nil {
			return err
		}
		if !found {
			// INV: CO-8 — a defensive backstop: holdAbsent has already found
			// the row in this transaction, and nothing else deletes it.
			_, markers := f.split(e)
			return fmt.Errorf("%w (CO-8): flush key %d: image omits %v and the shadow holds no row to complete them from", ErrInvariantViolation, e.Key, markers)
		}
		e.overlay(inShadowForm(c.columns))
		result.Completed++
	}
	if err := f.deleteRows(ctx, tx, keys); err != nil {
		return err
	}
	for i := range entries {
		e := &entries[i]
		switch e.Kind {
		case DeleteMarker:
			result.Deletes++
		case Image:
			present, markers := f.split(e)
			if len(markers) != 0 {
				return fmt.Errorf("%w (CO-8): flush key %d: image omits %v after completion", ErrInvariantViolation, e.Key, markers)
			}
			if err := f.insertRow(ctx, tx, e.Key, present, conv); err != nil {
				return err
			}
			result.Images++
		}
	}
	return nil
}

// constraintCollision reports whether err is the server refusing a write
// because a unique index or an exclusion constraint already admits a row
// that conflicts with it: the refusals a batch-wide reorder can resolve
// (CO-6).
func constraintCollision(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == sqlstateUniqueViolation || pgErr.Code == sqlstateExclusionViolation
}

// deadlocked reports whether err is the server rolling the flush back as a
// deadlock victim: the one failure a flush recovers from by running the
// same batch again.
func deadlocked(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == sqlstateDeadlockDetected
}

// deadlockedOr names a deadlock-victim rollback ErrBatchDeadlocked, keeping
// the server's error in the chain, and returns any other error as it is.
func (f *Flusher) deadlockedOr(err error) error {
	if !deadlocked(err) {
		return err
	}
	return fmt.Errorf("%w: %s.%s: %w", ErrBatchDeadlocked, f.shadow.Schema(), f.shadow.ShadowTable(), err)
}

package schemachange

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// defaultCheckpointInterval is how often a copy in progress writes its
// landed watermark to the checkpoint row when RunOptions leaves the
// interval zero.
const defaultCheckpointInterval = 10 * time.Second

// RunOptions bounds one copy-and-swap run. Zero values take the defaults
// of each step they configure. Applier, Catchup, and Live bound the steps
// only a run that decodes WAL has, and are not read by a quiesced run.
type RunOptions struct {
	// Shadow bounds the shadow build, inspection, cutover gate, the
	// shadow's ANALYZE before the swap, swapped table inspection, and old
	// table drop, and Discard's shadow drop and write fence removal, and
	// DiscardGone's shadow drop. NewRunner refuses a LockTimeout not
	// shorter than the StatementTimeout it runs beside, which is 30s when
	// left zero, so a LockTimeout of 30s or more needs a longer
	// StatementTimeout set too.
	Shadow Options
	// Copier bounds the copy.
	Copier copier.Options
	// Checksum bounds the verification pass.
	Checksum checksum.Options
	// Cutover bounds the swap and its ACCESS EXCLUSIVE acquisition, and,
	// in a live run, the wait outside the lock queue before the capture
	// ends, which lasts at most as long as its attempts and backoffs. Its
	// Clock and Sleep also time Discard's wait outside the lock queue
	// before the write fence removal, which Shadow's lock timeout bounds.
	Cutover CutoverOptions
	// Applier bounds each flush of captured changes into the shadow, and
	// the drain the swap runs under its lock.
	Applier applier.Options
	// Catchup bounds the catch-up cycles that apply the stream to the
	// shadow while the copy and the verification pass run. Its Tracker is
	// the caller's to set.
	Catchup applier.CatchupOptions
	// Tracker, when set, is the tracker of a longer run this one is step
	// Step of: the caller has called Start and calls Finish, and the Runner
	// reports its phases to it as that step. The copy is reported as
	// progress.OperationCopy with the copier as the work source, a live
	// run's wait for its capture to catch up to the marker as
	// progress.OperationCatchUp with the run's catch-up as the work source,
	// and the verification pass as progress.OperationChecksum with the
	// verifier as the work source; each phase starts the step again with
	// its own operation, so the step's elapsed time is the phase's. The
	// statement is left empty: no one statement is what a phase runs. It
	// replaces Copier.Tracker, Checksum.Tracker and Catchup.Tracker, which
	// must be left nil when it is set: a tracker reads one work source at
	// a time, and the Runner hands it the one the phase in progress owns.
	Tracker *progress.Tracker
	// Step is the 1-based step of the caller's run that Tracker reports
	// this run as; zero when Tracker is nil.
	Step int
	// Live bounds how the verification pass settles a chunk the stream was
	// still carrying changes for. Its Confirmed source is the run's own
	// catch-up and must be left nil. So must Flushes: the run's pass
	// recopies nothing (a divergence aborts it), and the flush gate a
	// repair needs is the run's own catch-up too. CarryKeys is the most
	// keys the pass may leave for the run's swap, which compares each of
	// them on both sides under its lock, after its drain; zero is
	// checksum.MaxCarryKeys, and a smaller value shortens what the swap
	// may read under ACCESS EXCLUSIVE at the cost of stopping, as
	// *checksum.UnresolvedError, a pass that leaves more. Zero means the
	// opposite on checksum.LiveOptions, where it leaves no key, and a Runner
	// cannot be asked to leave none: the smallest bound is one. A run that
	// left no key would stop on a row the application keeps rewriting, and
	// stop the same way on every retry, so the Runner always lets its swap
	// finish the proof. Poll also sets how often a copy the stream's lag
	// holds back reads the lag again, so a longer Poll is also a slower
	// release of a held copy once the lag falls.
	Live checksum.LiveOptions
	// KeepOld leaves the retained source under its derived _old name after
	// the swap (D9), for a rollback window the caller manages; the run
	// still reaches PhaseDone, with the write fence taken off the old
	// table so it can be renamed back and written. False drops it before
	// the row is done. The caller ends the window with InspectSwapped on
	// the done row's proof and DropOldTable, under the table's lock.
	KeepOld bool
	// ReplaceDone lets a Run that meets a row in PhaseDone — the record of
	// a run on the table that completed — delete that row inside its own
	// lock session and start fresh, so a second change on the table needs
	// no step between the two runs in which another engine could take the
	// lock. The one thing a done row can still stand for is a KeepOld
	// rollback window: a done row whose retained source still bears its
	// derived _old name is refused as resume-row-terminal, with the
	// remedy in the detail, as every done row is when this is false. A
	// failed row and a live row are never replaced.
	ReplaceDone bool
	// Restart lets a Run that meets a row before its swap committed — the
	// record of a run on the table that stopped — discard what that run
	// left, inside its own lock session, and start fresh: the shadow is
	// dropped, the write fence taken off a quiesced source or the slot
	// dropped for a live one, and the row deleted, in that order, so a
	// restart that stops partway leaves a row that still records what
	// stands. A relation under the shadow's name with no row to record it
	// is dropped the same way instead of being refused as
	// shadow-unrecorded. The one row a restart will not discard is a
	// cutover row whose swap the catalog shows committed: the change is
	// past the point of starting over, so the run is refused as
	// restart-swap-committed and the row is finished by a Run without
	// this set. A done row is governed by ReplaceDone, not by this.
	Restart bool
	// CheckpointInterval is how often the copy in progress saves its
	// landed watermark, so a run that stops mid-copy resumes from the last
	// save rather than from the start (TM-3). The copy also saves once as
	// soon as it first lands past the watermark the run began from, so a
	// copy shorter than the interval still leaves a save to resume from.
	// Zero means the default.
	CheckpointInterval time.Duration
	// Sleep waits between periodic saves, and in a live run between the
	// polls that wait for the catch-up to pass a marker and for a stopped
	// stream's backend to leave, and between the readings of the stream's
	// lag while the copy is held back by it; nil waits on the wall clock.
	// Tests inject one to drive the waits without real time passing; one
	// that returns at once lets a held-back copy's whole wait pass with no
	// time elapsed, so the copy is in effect not paced.
	Sleep func(ctx context.Context, d time.Duration) error
	// AfterCheckpoint, when set, is called after every successful save of
	// the checkpoint row with the row as saved, and is the run's one
	// progress signal: the phase saves call it on the caller's goroutine,
	// the periodic watermark saves on the copy's saving goroutine, so it
	// must be safe to call from either, and the periodic calls arrive once
	// the copy first lands past where the run began and then at
	// CheckpointInterval, not as the copy lands rows. An error it returns
	// stops the run there, with the row as the last save left it, so a
	// test can stop a run at any transition and resume it (TM-3 fault
	// hook) — except at the done save, which stops nothing: the change is
	// complete and recorded, and Run returns its Result beside the error.
	AfterCheckpoint func(ctx context.Context, cp checkpoint.Checkpoint) error
}

// validate refuses options a run could not honour: the shadow and cutover
// options, since every phase uses them, and the copier's, since a value
// the copier refuses would otherwise stop the run only once the shadow is
// built and the source fenced or its slot made (ST-6). A copier refusal
// wraps both ErrInvalidOptions and the copier's own sentinel. A copier
// pace is refused as well: a live run sets its own, from its catch-up's
// lag, and a quiesced run has no stream to fall behind. A negative slot
// lag ceiling is refused here too: a resume judges its slot by the
// ceiling before the catch-up that would refuse the value starts, and
// would read any slot as over it. The verifier's
// options are validated where they are consumed, by its constructor,
// except the cap on the keys a live pass may leave for the swap, which
// the pass would otherwise refuse only after the whole copy.
func (o RunOptions) validate() error {
	if err := o.Shadow.validate(); err != nil {
		return err
	}
	if err := o.Cutover.validate(); err != nil {
		return err
	}
	if err := o.Copier.Validate(); err != nil {
		return fmt.Errorf("%w: copier: %w", ErrInvalidOptions, err)
	}
	if o.Copier.Pace.Backlog != nil {
		return fmt.Errorf("%w: a live run paces its copy by its own catch-up's lag and a quiesced run has none; leave Copier.Pace zero", ErrInvalidOptions)
	}
	if o.Catchup.SlotLagCeiling < 0 {
		return fmt.Errorf("%w: slot lag ceiling %d is negative; use zero for the default", ErrInvalidOptions, o.Catchup.SlotLagCeiling)
	}
	if o.CheckpointInterval < 0 {
		return fmt.Errorf("%w: checkpoint interval %s is negative; use zero for the default", ErrInvalidOptions, o.CheckpointInterval)
	}
	if o.Live.Confirmed != nil {
		return fmt.Errorf("%w: the live verification pass reads the run's own catch-up; leave Live.Confirmed nil", ErrInvalidOptions)
	}
	if o.Live.Flushes != nil {
		return fmt.Errorf("%w: the live verification pass holds the run's own catch-up's flushes; leave Live.Flushes nil", ErrInvalidOptions)
	}
	if o.Live.CarryKeys < 0 || o.Live.CarryKeys > checksum.MaxCarryKeys {
		return fmt.Errorf("%w: live carry keys %d is outside 0 to %d; use zero for the default", ErrInvalidOptions, o.Live.CarryKeys, checksum.MaxCarryKeys)
	}
	return o.validateTracker()
}

func (o RunOptions) checkpointInterval() time.Duration {
	if o.CheckpointInterval == 0 {
		return defaultCheckpointInterval
	}
	return o.CheckpointInterval
}

func (o RunOptions) sleep() func(context.Context, time.Duration) error {
	if o.Sleep == nil {
		return sleepContext
	}
	return o.Sleep
}

// livePoll is how often a live run reads the catch-up's confirmed
// position while it waits for the marker that ends catching up: the same
// pace the live verification pass polls at and the copy, when its stream's
// lag holds it back, reads the lag again at, so one option sets all three.
func (o RunOptions) livePoll() time.Duration {
	if o.Live.Poll == 0 {
		return checksum.DefaultSettlePoll
	}
	return o.Live.Poll
}

// Runner drives one copy-and-swap change end to end: table lock, shadow
// build, copy, verification pass, cutover gate, swap, and old table drop,
// with the checkpoint row written at every transition so a run that stops
// anywhere resumes from the row (TM-3). Which of two runs it drives is
// read from the target's proof (preflight.CopySwapTarget.DecodesWAL):
//
//   - A quiesced run, for a target not proven to decode WAL. No writer
//     touches the source while the run is in progress: the Runner decodes
//     no WAL and applies no captured change, so the copy and the
//     verification pass are the whole proof of data equality (CO-1). The
//     Runner enforces that itself with a write fence on the source — a
//     statement trigger, enabled ALWAYS so that it fires in every session
//     whatever its session_replication_role, that refuses INSERT, UPDATE,
//     DELETE, and TRUNCATE with SQLSTATE WriteFenceSQLState — installed
//     before the copy starts and in place until the swap, across any stop
//     and resume in between. A writer that reaches the table while the
//     fence is in place gets an error. The swap confirms, under its
//     ACCESS EXCLUSIVE lock, that the fence is still there, of the shape
//     the install gave it, and enabled ALWAYS, and refuses as
//     CauseCutoverUnfenced when it was disabled, dropped, or replaced,
//     leaving the next Run to install it again and verify again. The
//     fence is not tamper-proof: a role that owns the table can disable
//     it, write, and put it back between the verification pass and the
//     swap, and that write is not seen.
//   - A live run, for a target proven to decode WAL. The source keeps
//     taking writes throughout: the run owns a replication slot under the
//     target's derived name, decodes the source's changes from it, and
//     applies them to the shadow beside the copy and the verification
//     pass, then drains the last of them under the swap's lock so the
//     renamed shadow holds every row the source held at the swap (CO-1,
//     ST-4). No fence is installed.
//
// The two runs never resume each other's rows: a row that names a slot and
// publication is a live run's, one that names neither a quiesced run's, and
// a Runner that finds the other kind refuses it as resume-mode-mismatch
// (ST-3). A row neither kind writes is refused as resume-row-decoding.
type Runner struct {
	cfg   dbconn.Config
	store *checkpoint.Store
	opts  RunOptions
	// paceWrap, when set, wraps the catch-up a live run's copy is paced
	// by. Tests set it: a real stream's lag crosses the pace mark only as
	// the timing of a run allows, and a wrapped reading crosses it on cue.
	paceWrap func(catchupStatus) catchupStatus
	// liveWrap, when set, wraps the catch-up a live run's verification
	// pass reads its confirmed position from. Tests set it: a real stream
	// lags the source at a pass's read only as the timing of a run allows,
	// and a wrapped catch-up can hold its flushes so the shadow lags on cue.
	liveWrap func(*applier.Catchup) checksum.ConfirmedSource
	// afterDiscardProof, when set, runs in DiscardByName between each
	// proof and the discard that takes the table lock. Tests set it: the
	// table changes between the two only as the timing of a caller allows,
	// and the hook changes it on cue.
	afterDiscardProof func()
}

// Result is what a completed run hands back.
type Result struct {
	// Checkpoint is the row as the run saved it last, in PhaseDone. It is
	// the row as written, not as read back: UpdatedAt, which the store
	// stamps from its own clock at the write, is zero here and is read
	// with Store.Inspect.
	Checkpoint checkpoint.Checkpoint
	// Shadow is the proof of the shadow the run built or resumed on.
	Shadow Proof
	// Swapped is the proof of the committed swap, made by this run's
	// cutover or re-derived from the catalog on resume. It is the zero
	// SwapProof when the run resumed after the retained source was already
	// dropped: the renames the swap performed cannot be read back once
	// one side of them is gone, and Shadow still names the live table.
	// SwapProven says which of the two Swapped is.
	Swapped SwapProof
	// SwapProven reports whether Swapped is a proof this run made or
	// re-derived. It is false only when the run resumed after the retained
	// source was already dropped, so a reader does not compare Swapped
	// against the zero value to learn that; the swap itself committed in
	// every run that returns. False does not mean the swap is in doubt.
	// Run returns the zero Result with an error from a stopped run, so the
	// field is read only when Checkpoint stands in PhaseDone.
	SwapProven bool
	// Verification is the report of the verification pass this run made,
	// or the zero Report when the run resumed after the swap had already
	// committed and so made none.
	Verification checksum.Report
	// FinishedEarlierSwap reports that the run resumed a row whose swap
	// the catalog already showed committed: it copied, verified, and
	// swapped nothing, and only finished the change an earlier run made
	// (dropped its slot, settled the retained source, recorded done).
	FinishedEarlierSwap bool
	// CarriedCompare is what this run's swap paid, under its ACCESS
	// EXCLUSIVE lock, to compare the keys its live verification pass left
	// for it: how many keys, and how long the compare ran inside the lock,
	// a share of the lock's hold rather than all of it. It is the zero
	// value for a swap that compared none (a quiesced run, or a live pass
	// that left no key) and when this run's cutover did not make the swap.
	// A swap whose commit this run never heard of, and found committed in
	// the catalog, still reports the compare its attempt ran.
	CarriedCompare CarriedCompare
	// OldTableDropped reports whether the retained source is gone when the
	// run returns: dropped by this run, or found already dropped by the
	// run that was resumed. It is false under KeepOld.
	OldTableDropped bool
	// Reconciled reports whether the run found its slot gone when it
	// resumed and replaced it in reconcile mode (ST-4) before its stream
	// reopened; Reconciliation is then the recopy pass's outcome, the zero
	// Outcome when nothing had landed to recopy. A tree is recopied one
	// leaf pair at a time: its Reconciliation is the zero Outcome, and
	// LeafReconciliations holds each leaf's pass in the build's order.
	Reconciled          bool
	Reconciliation      checksum.Outcome
	LeafReconciliations []checksum.Outcome
	// CopyPaced is how far a live run's copy was held back by the WAL its
	// stream had yet to confirm: the zero Paced for a quiesced run, for a
	// run that resumed past the copy, and for a copy the stream kept up
	// with. It counts this run's copy alone, not a stopped run's before it.
	// A run the slot lag ceiling stopped carries the same count on the
	// *decode.SlotLagExceededError it returns.
	CopyPaced copier.Paced
	// Statistics is the outcome of the ANALYZE this run made of its shadow
	// after the cutover gate and before the swap, which the swapped-in
	// table's planner statistics come from. An ANALYZE that ran out of its
	// budgets or that the server rejected stops nothing, so it is reported
	// here rather than returned; a lost table lock, a refusal, or an ended
	// context stops the run instead. A run that only finished an earlier
	// swap (FinishedEarlierSwap) made no ANALYZE: Statistics reports the
	// swapped-in table as not analyzed when it has never been analyzed or
	// its statistics could not be read, and is nil otherwise.
	Statistics *ShadowStatistics
}

// NewRunner prepares runs over the database cfg names, writing the
// checkpoint row through store. It refuses a nil store and options a run
// could not honour. cfg opens the dedicated connection the table lock
// session holds for the run; every other statement runs on the pool
// handed to Run, which must hold MinPoolConns(opts.Copier) connections,
// and store writes through its own pool. All three must
// name one database: each working transaction confirms the table lock
// from the pool it runs on, and a pool that reaches another database sees
// no lock and refuses as shadow-lock-unconfirmed before writing anything.
func NewRunner(cfg dbconn.Config, store *checkpoint.Store, opts RunOptions) (*Runner, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: a run requires a checkpoint store", ErrInvariantViolation)
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return &Runner{cfg: cfg, store: store, opts: opts}, nil
}

// Run carries target through the gated statement st, or resumes the run
// its checkpoint row records, and returns once the change is complete and
// the row is in PhaseDone. A pool smaller than MinPoolConns for the run's
// copy options is refused first, with an error wrapping
// executor.ErrPoolTooSmall, before the lock is taken or anything is read
// or written. It then takes the table's lock for the whole run (LK-1),
// makes sure the checkpoint table exists, reads the target's row, and
// dispatches on what it finds:
//
//   - No row: the shadow is built from st and the row saved in
//     PhaseCopying, with st's text — for a quiesced run with the write
//     fence put on the source first, for a live run naming the slot the
//     run is about to make. A relation already under the shadow's name is
//     refused as shadow-unrecorded, since no row says what built it
//     (ST-2). A first save whose row does not land drops the shadow, and
//     the fence, again, so the next Run starts fresh rather than meeting
//     that refusal.
//   - Any other row records a run of the statement it carries, and st
//     must be that statement — the same operations on the same table,
//     compared as parsed — or the row is refused as resume-row-mismatch
//     before anything is touched: a resume completes the change the row
//     records, never the one the caller changed its mind to.
//   - A row before its cutover: the shadow under the row's name is
//     inspected and its proof must equal the one the row carries, or the
//     row is refused as resume-row-mismatch — or as resume-source-changed
//     when the shadow is the row's and the source alone changed since the
//     build, which wraps a *StandingRunError naming what the run leaves;
//     the run continues from the row's phase and watermark. A row whose shadow no relation bears is
//     refused as resume-shadow-gone, the counterpart of shadow-unrecorded,
//     and the row — with the slot a live row names — is left for the
//     operator to drop and delete. A live run reads its slot too
//     (InspectResume): a slot that is gone or that the server reports lost
//     is replaced in reconcile mode (ST-4) before any stream opens.
//   - A row in PhaseCutover: whether the swap committed is read from the
//     catalog (LK-4) — a committed swap continues at the old table drop,
//     a swap that rolled back is verified and gated again and swapped,
//     after a live run has caught up again from the row's position. A
//     rolled-back swap's row is held against its shadow as a row before
//     its cutover is, resume-shadow-gone included.
//   - A terminal row is refused as resume-row-terminal: the run it
//     records has ended, and a caller that means to run the table again
//     deletes it first with Store.Delete, under the table's lock — or
//     sets RunOptions.ReplaceDone, under which a done row whose retained
//     source is gone is deleted here, inside this run's lock session, and
//     the run starts fresh; a failed row is refused either way.
//   - A row of the other kind of run — one naming a slot and publication,
//     met by a quiesced Runner; one naming neither, met by a live Runner —
//     is refused as resume-mode-mismatch, and a row neither kind writes —
//     one naming a slot or a publication alone, or naming neither in a
//     phase only a live run enters — as resume-row-decoding.
//
// A quiesced run's phases then run in order — the write fence on the
// source, installed over the one a stopped run left; copy, saving the
// landed watermark once its first chunk past the row's lands, every
// CheckpointInterval after, and when the copy ends; one
// verification pass through the complete watermark under
// checksum.DivergenceAbort; the cutover gate; an ANALYZE of the shadow,
// so the table the swap moves in has planner statistics, whose budget or
// server failure is reported on Result.Statistics and stops nothing; the row saved in
// PhaseCutover; the swap; the old table drop, or under KeepOld the fence
// taken off the old table; the row saved in PhaseDone.
//
// A live run opens its stream at the row's last applied position and
// applies the source's changes to the shadow in the background for as
// long as the shadow is being filled: through the copy, which saves the
// applied position beside the watermark; through PhaseCatchingUp, which
// ends once the stream has confirmed past a marker written to the WAL
// after the copy; and through one live verification pass under
// checksum.DivergenceAbort, which settles each chunk the stream was still
// carrying changes for; then the cutover gate and the shadow's ANALYZE, as
// for a quiesced run, with the stream still applied. Capture then stops,
// the row is saved in PhaseCutover with the position confirmed so far,
// and the swap applies every change committed since under its own lock,
// in its own transaction, before it renames — so the renamed shadow
// holds every row the source held at the swap (CO-1). The slot is
// dropped once the swap has committed, then the old table is dropped or
// kept as for a quiesced run and the row saved in PhaseDone.
//
// The row is never written to PhaseFailed: a run that stops leaves the
// row where its last save put it, with the fence or the slot in place,
// and the next Run resumes from there. A run that stopped under a
// verification difference is wedged in PhaseVerifying until the operator
// finds the cause, drops the shadow with DropShadow, takes the fence off
// with DropWriteFence or drops the slot with decode.DropSlot, and deletes
// the row, or runs the statement again with RunOptions.Restart, which
// does those steps under the run's own lock; no Run without the restart
// goes back to the copy. A run the cutover gate stops because the source
// or the shadow changed under it (cutover-schema-drift,
// cutover-fidelity-drift) cannot go on either, and returns the refusal
// with a *StandingRunError beside it naming the shadow, the fence or the
// slot, and the row it leaves for a restart or Runner.Discard. A resume
// refused because the shadow under its name changed (resume-row-mismatch),
// or because its slot is held or already over the slot lag ceiling
// (resume-slot-held, resume-slot-backlog), and a run or a resume refused
// because the catalog changed under its conversions
// (copy-conversion-drift), carry the same, though the last three go on
// once their cause is acted on. A run that stopped on a data fault (IsDataFault)
// — the server rejecting the rows as the statement would shape them, in
// the copy, the stream's apply, or the swap's drain — is the one stop the Runner does not leave to resume,
// since every resume would meet the same rows: it is discarded whole
// under this run's lock session, as RunOptions.Restart would discard it,
// and the error returned is an *AbandonedError carrying the fault; the
// next Run of the statement starts from the beginning. A cutover row is
// still answered by the catalog first, and one whose swap committed is
// refused as restart-swap-committed rather than discarded. Every error is
// returned as the step returned it, with a lost table lock reported as
// shadow-lock-lost, and with the zero Result — except when the run is
// complete and its done row saved and only what came after failed:
// AfterCheckpoint handed the done row, or the release of the lock
// session. The change is then done and recorded, so the Result is
// returned as it stands with that error alongside, and
// Result.Checkpoint.Phase in PhaseDone is how a caller tells that case
// from a stopped run.
func (r *Runner) Run(ctx context.Context, pool *pgxpool.Pool, target preflight.CopySwapTarget, st statement.Statement) (result Result, err error) {
	if err := checkProof(target); err != nil {
		return Result{}, err
	}
	if err := CheckPool(pool, r.opts.Copier); err != nil {
		return Result{}, err
	}
	lock, err := dbconn.AcquireTableLock(ctx, r.cfg, target.Schema(), target.Table())
	if err != nil {
		return Result{}, err
	}
	defer func() {
		// A session that lost the lock closes itself; releasing it would
		// only report that the lock was not held. The release outlives the
		// caller's context, since the lock is held for the run and not for
		// the call, but is bounded so a cancelled run against a server that
		// has stopped answering still returns.
		if lock.Err() == nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbconn.DefaultConnectTimeout)
			defer cancel()
			err = errors.Join(err, lock.Release(releaseCtx))
		}
	}()
	result, err = r.run(ctx, pool, lock, target, st)
	if err == nil {
		return result, nil
	}
	err = lockLossCause(lock, fmt.Errorf("run %s.%s: %w", target.Schema(), target.Table(), err))
	if result.Checkpoint.Phase != checkpoint.PhaseDone {
		return Result{}, err
	}
	return result, err
}

func (r *Runner) run(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement) (Result, error) {
	if err := r.store.Ensure(ctx); err != nil {
		return Result{}, err
	}
	state, err := r.dispatch(ctx, pool, lock, target, st)
	if err != nil {
		return Result{}, err
	}
	result := Result{Shadow: state.proof, FinishedEarlierSwap: state.swapped}
	if state.swapped {
		state.statistics = finishedSwapStatistics(ctx, pool, state.proof.ShadowOID)
	} else {
		report, err := r.swap(ctx, pool, lock, target, &state)
		result.Verification = report
		if err != nil {
			err = driftRefusal(err, state.cp.Schema, state.cp.Table)
			err = withStandingRun(err, state.cp)
			return Result{}, r.abandonOnDataFault(ctx, pool, lock, target, &state, err)
		}
	}
	result.Reconciled = state.reconciled
	result.Reconciliation = state.reconciliation
	result.LeafReconciliations = state.leafReconciliations
	result.CopyPaced = state.copyPaced
	result.Statistics = state.statistics
	if target.DecodesWAL() {
		// The swap has committed, so the slot has carried its last change;
		// a run resumed on a swapped row drops the slot it left too.
		if err := decode.DropSlot(ctx, r.cfg, pool, state.cp.SlotName); err != nil {
			return Result{}, err
		}
	}
	if !state.oldTableGone {
		// A swap found with its retained source already dropped has no
		// SwappedTable to report; Result.Swapped stays zero and SwapProven
		// says so.
		result.Swapped = state.swappedTable.Proof()
		result.SwapProven = true
		result.CarriedCompare = state.swappedTable.CarriedCompare()
	}
	if !state.oldTableGone {
		if err := r.settleOldTable(ctx, pool, lock, &state); err != nil {
			return Result{}, err
		}
	}
	result.OldTableDropped = state.oldTableGone
	// save moves the state's row to done only once the store's write has
	// landed, so the state's phase, not the error, says whether the change
	// is recorded: an error with the row done is AfterCheckpoint's, and
	// the change it reports on is complete, so the Result stands beside
	// it.
	err = r.save(ctx, lock, &state, checkpoint.PhaseDone)
	if state.cp.Phase != checkpoint.PhaseDone {
		return Result{}, err
	}
	// The row as saved is the row the run leaves; reading it back could
	// only fail a change that is complete and recorded.
	result.Checkpoint = state.cp
	return result, err
}

// settleOldTable finishes with the retained source after the swap: drops
// it, or under KeepOld takes the write fence off it, since the fence rode
// the rename and a table kept for a rollback window has to take writes
// the moment it is renamed back.
func (r *Runner) settleOldTable(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, state *runState) error {
	if r.opts.KeepOld {
		return dropWriteFenceFromOld(ctx, pool, lock, state.swappedTable, r.opts.Shadow)
	}
	err := DropOldTable(ctx, pool, lock, state.swappedTable, r.opts.Shadow)
	if err != nil && !errors.Is(err, ErrOldTableNotFound) {
		return err
	}
	state.oldTableGone = true
	return nil
}

// swap carries a run that has not swapped yet from the row's phase through
// the swap, as the target's kind prescribes, and returns the verification
// pass's report. The state's swap fields are set once the swap committed.
func (r *Runner) swap(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) (checksum.Report, error) {
	if target.DecodesWAL() {
		return r.swapLive(ctx, pool, lock, target, state)
	}
	return r.swapQuiesced(ctx, pool, lock, target, state)
}

// swapQuiesced fills and swaps the shadow of a quiesced run: the copy, when
// the row is still in it; the verification pass; the cutover gate; the
// row saved in PhaseCutover; the swap with nothing to drain. A shadow
// tree is filled and verified one leaf pair at a time (proveQuiescedTree).
func (r *Runner) swapQuiesced(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) (checksum.Report, error) {
	ready, report, err := r.proveQuiesced(ctx, pool, lock, target, state)
	if err != nil {
		return report, err
	}
	if err := r.analyzeShadowStatistics(ctx, pool, lock, state); err != nil {
		return report, err
	}
	if state.cp.Phase != checkpoint.PhaseCutover {
		// INV: LK-4 — the row says cutover before the swap is attempted.
		if err := r.save(ctx, lock, state, checkpoint.PhaseCutover); err != nil {
			return report, err
		}
	}
	swapped, err := Cutover(ctx, pool, lock, ready, nil, r.cutoverOptions().withWriteFence())
	if err != nil {
		return report, err
	}
	state.swappedTable = swapped
	state.swapped = true
	return report, nil
}

// proveQuiesced carries a quiesced run from the row's phase to the
// cutover gate's proof: the copy, when the row is still in it, the
// verification pass, and the gate.
func (r *Runner) proveQuiesced(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state *runState) (CutoverReady, checksum.Report, error) {
	if target.Tree() {
		return r.proveQuiescedTree(ctx, pool, lock, target, state)
	}
	if state.cp.Phase == checkpoint.PhaseCopying {
		if err := r.copy(ctx, pool, lock, target, state); err != nil {
			return CutoverReady{}, checksum.Report{}, err
		}
	}
	verified, report, err := r.verify(ctx, pool, lock, target, *state)
	if err != nil {
		return CutoverReady{}, report, err
	}
	ready, err := GateCutover(ctx, pool, lock, state.built, verified, r.opts.Shadow)
	return ready, report, err
}

// verify runs a quiesced run's one verification pass through the row's
// complete watermark and returns the proof it minted with its report.
func (r *Runner) verify(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, state runState) (checksum.VerifiedShadow, checksum.Report, error) {
	return r.verifyWith(ctx, lock, target, verifyScope{shadow: state.built, through: state.cp.Watermark}, func(ctx context.Context, verifier *checksum.Verifier) (checksum.Outcome, error) {
		// INV: CO-3 — the policy is stated: a quiesced run has no writer to
		// explain a difference, so a difference stops it.
		return verifier.Check(ctx, pool, state.cp.Watermark, checksum.DivergenceAbort)
	})
}

// verifyPass is one verification pass over the row's complete watermark,
// made with the verifier the run built for it.
type verifyPass func(ctx context.Context, verifier *checksum.Verifier) (checksum.Outcome, error)

// verifyScope is what one verification pass covers: a shadow and its
// source — the table's, or one leaf pair of a tree — and the frontier the
// row records the copy of that pair landed through.
type verifyScope struct {
	shadow  copier.Shadow
	through copier.Watermark
}

// verifyWith builds the verifier for the scope's shadow, runs pass with
// it, and returns the proof the pass minted with its report. A scope the
// row records short of the complete watermark is refused: the copy saved
// it, so the copy ended short of the key space.
func (r *Runner) verifyWith(ctx context.Context, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, scope verifyScope, pass verifyPass) (checksum.VerifiedShadow, checksum.Report, error) {
	schema, table := scope.shadow.Schema(), scope.shadow.SourceTable()
	if !scope.through.Complete() {
		// INV: CO-4
		return checksum.VerifiedShadow{}, checksum.Report{}, fmt.Errorf("%w (CO-4): checkpoint row records the copy of %s.%s with a watermark short of the key space", ErrInvariantViolation, schema, table)
	}
	verifier, err := checksum.NewVerifier(target, scope.shadow, lock, r.checksumOptions())
	if err != nil {
		return checksum.VerifiedShadow{}, checksum.Report{}, err
	}
	r.startPhase(progress.OperationChecksum)
	outcome, err := pass(ctx, verifier)
	if err != nil {
		return checksum.VerifiedShadow{}, outcome.Report, err
	}
	verified, minted := outcome.VerifiedShadow()
	if !minted {
		// INV: CO-1
		return checksum.VerifiedShadow{}, outcome.Report, fmt.Errorf("%w (CO-1): a clean pass through the complete watermark of %s.%s minted no verified shadow", ErrInvariantViolation, schema, table)
	}
	return verified, outcome.Report, nil
}

// save writes the row in phase, with the watermark the state carries, and
// hands the row as saved to AfterCheckpoint. The state's row is the row as
// saved only once both have succeeded.
func (r *Runner) save(ctx context.Context, lock *dbconn.TableLockSession, state *runState, phase checkpoint.Phase) error {
	cp := state.cp
	cp.Phase = phase
	if err := r.store.Save(ctx, lock, cp); err != nil {
		return err
	}
	state.cp = cp
	return r.afterCheckpoint(ctx, cp)
}

func (r *Runner) afterCheckpoint(ctx context.Context, cp checkpoint.Checkpoint) error {
	if r.opts.AfterCheckpoint == nil {
		return nil
	}
	if err := r.opts.AfterCheckpoint(ctx, cp); err != nil {
		return fmt.Errorf("after the checkpoint in phase %s: %w", cp.Phase, err)
	}
	return nil
}

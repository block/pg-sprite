package loadproof_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// defaultLibraryImmediateResults is where the immediate-resume variant of
// the library proof writes its record, beside the other proofs'.
const defaultLibraryImmediateResults = "results-library-immediate.json"

// resumePolicy is how the host makes the call after a stop.
type resumePolicy int

const (
	// resumeOnceIdle waits for the server to let go of the slot the
	// stopped call held, then makes one call.
	resumeOnceIdle resumePolicy = iota
	// resumeAtOnce makes the call at once while a stand-in for a lost
	// host's stream still holds the slot, and calls again while the call
	// is refused as resume-slot-held.
	resumeAtOnce
)

// lingeringHolderTimeout is the wal_sender_timeout the stand-in for a lost
// host's stream sets on its own connection. The stand-in never answers the
// server, so its walsender holds the slot until the server ends it this
// long after the stream started, as it ends the walsender of a host that
// died or lost its network mid-stream. It is long enough that the
// resuming call reaches its slot inspection while the slot is still held,
// and short enough to keep the proof quick.
const lingeringHolderTimeout = 5 * time.Second

// holderAttachDeadline bounds the wait for the server to show the
// stand-in's walsender holding the slot once its stream has started.
const holderAttachDeadline = 30 * time.Second

// holderCloseDeadline bounds the close of the stand-in's connection, which
// the server has usually ended by then.
const holderCloseDeadline = 10 * time.Second

// slotHeldRetryDeadline bounds a resume that keeps being refused as
// resume-slot-held: the server ends the stand-in's walsender
// lingeringHolderTimeout after its stream started, and slotReleaseMargin
// covers a server slow to end it.
const slotHeldRetryDeadline = lingeringHolderTimeout + slotReleaseMargin

// maxHeldRetryBackoff caps the wait between two calls refused as
// resume-slot-held.
const maxHeldRetryBackoff = time.Second

// heldRetryBackoff is how long the host waits after its retry-th call
// refused as resume-slot-held (from 1) before it calls again: doubling
// from the harness's poll interval up to maxHeldRetryBackoff, so the calls
// stay few over a holder's wal_sender_timeout and the first one after the
// holder lets go comes soon.
func heldRetryBackoff(retry int) time.Duration {
	wait := commitPollInterval
	for i := 1; i < retry && wait < maxHeldRetryBackoff; i++ {
		wait *= 2
	}
	return min(wait, maxHeldRetryBackoff)
}

// slotHeldRefusal reports whether v is migrate.Run's refusal of a resume
// whose slot another backend holds, read from the verdict's typed cause as
// a host reads it.
func slotHeldRefusal(v verdict.Verdict) bool {
	if v.Outcome != verdict.OutcomeRefused {
		return false
	}
	return v.Cause == verdict.Cause(schemachange.CauseResumeSlotHeld)
}

// lingeringHolder is the stand-in for a lost host's stream: a replication
// connection streaming from the stopped run's slot that never reads or
// answers again, so its walsender holds the slot until the server's
// wal_sender_timeout ends it. It confirms nothing, so the slot's position
// does not move.
type lingeringHolder struct {
	conn *pgconn.PgConn
	pid  uint32
	once sync.Once
}

// holdSlotAsALostHost starts the stand-in's stream on the slot the
// checkpoint row names and returns once the server shows its walsender
// holding the slot. The cancelled call has already let go of the slot
// when it returns — its capture waits for that before Run returns — so
// without the stand-in a resume at once never meets the slot held. The
// connection is closed on cleanup if the caller has not closed it.
func holdSlotAsALostHost(t *testing.T, ctx context.Context, h host, table testutil.WorkloadTable) (*lingeringHolder, error) {
	t.Helper()
	cp, err := h.store.Inspect(ctx, table.Schema, table.Table)
	if err != nil {
		return nil, fmt.Errorf("inspect the checkpoint row before holding its slot: %w", err)
	}
	if cp.SlotName == "" {
		return nil, fmt.Errorf("the stopped live run's row in %s names no slot", cp.Phase)
	}
	if cp.PublicationName == "" {
		return nil, fmt.Errorf("the stopped live run's row in %s names no publication", cp.Phase)
	}
	timeout := strconv.FormatInt(lingeringHolderTimeout.Milliseconds(), 10)
	conn, err := dbconn.ConnectReplication(ctx, h.conn, func(c *pgconn.Config) {
		c.RuntimeParams["wal_sender_timeout"] = timeout
	})
	if err != nil {
		return nil, fmt.Errorf("connect the stand-in stream: %w", err)
	}
	holder := &lingeringHolder{conn: conn, pid: conn.PID()}
	t.Cleanup(func() { holder.close(t) })
	publication := "'" + strings.ReplaceAll(cp.PublicationName, "'", "''") + "'"
	// A start position of zero streams from the slot's confirmed position.
	err = pglogrepl.StartReplication(ctx, conn, cp.SlotName, 0, pglogrepl.StartReplicationOptions{
		Mode:       pglogrepl.LogicalReplication,
		PluginArgs: []string{"proto_version '1'", "publication_names " + publication},
	})
	if err != nil {
		return nil, fmt.Errorf("start the stand-in stream on slot %s: %w", cp.SlotName, err)
	}
	if err := waitForHolder(ctx, h.pool, cp.SlotName, holder.pid); err != nil {
		return nil, err
	}
	return holder, nil
}

// waitForHolder waits until the server shows backend pid holding slot.
func waitForHolder(ctx context.Context, pool *pgxpool.Pool, slot string, pid uint32) error {
	giveUp := time.NewTimer(holderAttachDeadline)
	defer giveUp.Stop()
	poll := time.NewTicker(commitPollInterval)
	defer poll.Stop()
	for {
		holder, found, err := slotHolder(ctx, pool, slot)
		if err != nil {
			return fmt.Errorf("read replication slot %s: %w", slot, err)
		}
		if !found {
			return fmt.Errorf("the stopped run's slot %s is gone, so there is no stream to resume", slot)
		}
		if int64(holder) == int64(pid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the stand-in stream to hold slot %s: %w", slot, ctx.Err())
		case <-giveUp.C:
			return fmt.Errorf("slot %s is held by backend %d, not the stand-in's %d, after %s", slot, holder, pid, holderAttachDeadline)
		case <-poll.C:
		}
	}
}

// close closes the stand-in's connection once, logging a close the server
// had already cut short.
func (l *lingeringHolder) close(t *testing.T) {
	l.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), holderCloseDeadline)
		defer cancel()
		if err := l.conn.Close(ctx); err != nil {
			t.Logf("close the stand-in stream of backend %d: %v", l.pid, err)
		}
	})
}

// slotHeldRetries is what a resume at once met before its call went
// through: how many calls were refused as resume-slot-held, and how long
// after the first call the one that went through started.
type slotHeldRetries struct {
	count  int
	waited time.Duration
}

// runRetryingWhileSlotHeld makes the host's call after a stop at once, as
// a host that does not wait for the slot does, and calls again while Run
// refuses it as resume-slot-held, as retryWhileSlotHeld does, for at most
// slotHeldRetryDeadline. A refused call must give back the host's
// connections and leave the table's checkpoint row exactly as it was
// before the first call, UpdatedAt included, so a refusal that saved
// anything is reported rather than absorbed by the next call.
func runRetryingWhileSlotHeld(ctx context.Context, h host, table testutil.WorkloadTable, stop stopPoint, started time.Time) (attempt, slotHeldRetries, error) {
	before, err := h.store.Inspect(ctx, table.Schema, table.Table)
	if err != nil {
		return attempt{}, slotHeldRetries{}, fmt.Errorf("inspect the checkpoint row before the resume: %w", err)
	}
	call := func(ctx context.Context) (attempt, error) {
		return runAttempt(ctx, h, stop, started)
	}
	afterRefusal := func(ctx context.Context) error {
		if err := waitForConnsReturned(ctx, h); err != nil {
			return err
		}
		after, err := h.store.Inspect(ctx, table.Schema, table.Table)
		if err != nil {
			return fmt.Errorf("inspect the checkpoint row after the refusal: %w", err)
		}
		if !reflect.DeepEqual(before, after) {
			return fmt.Errorf("the refusal changed the checkpoint row: was %+v, now %+v", before, after)
		}
		return nil
	}
	return retryWhileSlotHeld(ctx, call, afterRefusal, heldRetryBackoff, slotHeldRetryDeadline)
}

// retryWhileSlotHeld makes call, and makes it again after backoff(retry)
// while its verdict is a refusal as resume-slot-held, for at most
// deadline. It returns the first call that was not refused that way, with
// the retries before it. After each refused call afterRefusal checks what
// the host requires of a refusal before it calls again. Its own error is
// the host's: a call's error, a refused call afterRefusal rejects, or a
// slot still held at the deadline, which wraps errSlotStillHeld. A call
// in flight when the deadline passes runs to its end under ctx, and no
// call starts once the monotonic clock has reached the deadline.
func retryWhileSlotHeld(ctx context.Context, call func(context.Context) (attempt, error), afterRefusal func(context.Context) error, backoff func(retry int) time.Duration, deadline time.Duration) (attempt, slotHeldRetries, error) {
	began := time.Now()
	stopAt := began.Add(deadline)
	var held slotHeldRetries
	for {
		callStarted := time.Now()
		a, err := call(ctx)
		if err != nil {
			return a, held, err
		}
		if !slotHeldRefusal(a.verdict) {
			held.waited = callStarted.Sub(began)
			return a, held, nil
		}
		held.count++
		if err := afterRefusal(ctx); err != nil {
			return a, held, fmt.Errorf("call refused as %s: %w", schemachange.CauseResumeSlotHeld, err)
		}
		// The wait ends at the deadline at the latest, and the clock, not a
		// context's timer, decides whether another call starts: a
		// context's deadline is recorded by a timer callback that can run
		// after the wait has woken at the same instant.
		wait := time.NewTimer(min(backoff(held.count), time.Until(stopAt)))
		select {
		case <-ctx.Done():
			wait.Stop()
			return a, held, fmt.Errorf("resume refused as %s %d times: %w", schemachange.CauseResumeSlotHeld, held.count, context.Cause(ctx))
		case <-wait.C:
		}
		if !time.Now().Before(stopAt) {
			return a, held, fmt.Errorf("resume refused as %s %d times: %w after %s", schemachange.CauseResumeSlotHeld, held.count, errSlotStillHeld, deadline)
		}
	}
}

// requireEveryResumeMetTheHeldSlot holds a resume-at-once run to the
// scenario it proves: every call after a stop was made while the stand-in
// held the slot, and was refused as resume-slot-held at least once before
// it went through.
func requireEveryResumeMetTheHeldSlot(t *testing.T, attempts []attemptInfo) {
	t.Helper()
	require.Greater(t, len(attempts), 1, "the run made no call after a stop")
	for _, a := range attempts[1:] {
		require.NotZero(t, a.SlotHolderPID, "attempt %d resumed with no stand-in holding the slot", a.Attempt)
		require.Positive(t, a.SlotHeldRetries,
			"attempt %d resumed at once while backend %d held the slot, so its first call is refused as %s", a.Attempt, a.SlotHolderPID, schemachange.CauseResumeSlotHeld)
	}
}

// The library proof with a host that does not wait for the slot: after
// each stop a stand-in for a lost host's stream holds the stopped run's
// slot, the host calls Run again at once, and it calls again while Run
// refuses the resume as resume-slot-held, until the server ends the
// stand-in's walsender. Every resume must meet the refusal at least once,
// and the run is judged by the library proof's own oracles.
func TestLoadProofLibraryImmediateResume(t *testing.T) {
	if os.Getenv("LOAD_PROOF_LIBRARY_IMMEDIATE") != "1" {
		t.Skip("set LOAD_PROOF_LIBRARY_IMMEDIATE=1 to run the library load proof's immediate-resume variant; `make load-proof-library-immediate` sets everything")
	}
	runLibraryProof(t, defaultLibraryImmediateResults, resumeAtOnce)
}

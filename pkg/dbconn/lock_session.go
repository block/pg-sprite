package dbconn

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrCloseAfterRelease reports that a lock session's unlock succeeded, so
// the lock was held until then and is released, but closing the session's
// connection failed. The server ends the backend when the connection goes.
var ErrCloseAfterRelease = errors.New("the lock was released, but its session did not close cleanly")

// lockSession is the dedicated PostgreSQL session that carries one
// session-scoped advisory lock: the keepalive that confirms the lock is
// still held, the loss signal, and the release. A TableLockSession (LK-1)
// and a RunLockSession (LK-6) each embed one; they differ only in the key
// and in how they acquire it.
type lockSession struct {
	// what names the lock in the session's own errors, such as "table lock".
	what string
	// invariant is the invariant a lost lock breaches, such as "LK-1".
	invariant string
	// lostSentinel, when set, is the sentinel every loss the keepalive
	// records carries, with ErrInvariantViolation, so a caller that
	// watches Err or Bind's cause can tell this lock's loss apart.
	lostSentinel error
	// ref is the lock as pg_locks reports it.
	ref advisoryLockRef
	// unlockSQL releases the lock, with unlockArgs bound; it returns
	// whether the session held it.
	unlockSQL  string
	unlockArgs []any

	pid uint32
	// backendStart is the session's pg_stat_activity.backend_start. With pid
	// it identifies the session from any other connection to the server.
	backendStart time.Time
	conn         *pgx.Conn

	stop      chan struct{}
	done      chan struct{}
	wg        sync.WaitGroup
	opMu      sync.Mutex
	releaseMu sync.Mutex

	stateMu    sync.Mutex
	lostErr    error
	released   bool
	releaseErr error
}

// startMonitor begins the keepalive. ctx is the acquisition context; the
// keepalive outlives it and ends on Release or on a detected loss.
func (s *lockSession) startMonitor(ctx context.Context, keepalive time.Duration) {
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	s.wg.Go(func() { s.monitor(context.WithoutCancel(ctx), keepalive) })
}

func (s *lockSession) monitor(ctx context.Context, keepalive time.Duration) {
	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, keepalive)
			s.opMu.Lock()
			held, err := sessionHoldsAdvisoryLock(checkCtx, s.conn, s.ref)
			s.opMu.Unlock()
			cancel()
			if err != nil {
				// INV: LK-1, LK-6 — an unconfirmable dedicated session is lock loss.
				s.markLost(s.lossError(fmt.Errorf("%s keepalive: %w", s.what, err)))
				s.closeAfterLoss(ctx)
				return
			}
			if !held {
				// INV: LK-1, LK-6 — a responsive session without its lock is lock loss.
				s.markLost(s.lossError(fmt.Errorf("%w: %s: %s is no longer held by its session", ErrInvariantViolation, s.invariant, s.what)))
				s.closeAfterLoss(ctx)
				return
			}
		}
	}
}

func (s *lockSession) closeAfterLoss(parent context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), DefaultConnectTimeout)
	defer cancel()
	s.opMu.Lock()
	err := s.conn.Close(ctx)
	s.opMu.Unlock()
	if err != nil {
		s.stateMu.Lock()
		s.lostErr = errors.Join(s.lostErr, fmt.Errorf("close lost %s session: %w", s.what, err))
		s.stateMu.Unlock()
	}
}

// lossError marks err as this lock's loss: with lostSentinel, when the
// session has one, and with ErrInvariantViolation, which a lost lock
// breaches.
func (s *lockSession) lossError(err error) error {
	if s.lostSentinel == nil {
		return err
	}
	if errors.Is(err, ErrInvariantViolation) {
		return fmt.Errorf("%w: %w", s.lostSentinel, err)
	}
	return fmt.Errorf("%w (%s): %w: %w", ErrInvariantViolation, s.invariant, s.lostSentinel, err)
}

func (s *lockSession) markLost(err error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.lostErr != nil || s.released {
		return
	}
	s.lostErr = err
	close(s.done)
}

// BackendPID returns the dedicated session's backend PID.
func (s *lockSession) BackendPID() uint32 { return s.pid }

// BackendStart returns when the dedicated session's backend started, as
// pg_stat_activity reports it. A PID is unique only within one server, so a
// caller proving from another connection that it reaches the lock's server
// matches the holder's PID and BackendStart together.
func (s *lockSession) BackendStart() time.Time { return s.backendStart }

// Bind derives a context from parent that is also cancelled when this
// session ends: with Err as the cause when the lock is lost, and with
// context.Canceled on Release. Work the lock protects runs under the
// returned context so a lost lock cancels every statement in flight instead
// of relying on the caller to watch Done. The returned stop function ends
// the watcher and cancels the context; callers defer it.
func (s *lockSession) Bind(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-s.done:
			cancel(s.Err())
		case <-ctx.Done():
		}
	})
	return ctx, func() {
		cancel(nil)
		wg.Wait()
	}
}

// Done closes when the session is released or loses the lock unexpectedly.
func (s *lockSession) Done() <-chan struct{} { return s.done }

// Err returns nil while held or after a clean release, and the reason after loss.
func (s *lockSession) Err() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.lostErr
}

// Release unlocks and closes the dedicated session. Calls after the first
// return the first call's result. A lock the session no longer held at the
// unlock is reported as ErrInvariantViolation. A close that fails after the
// unlock succeeded is reported as ErrCloseAfterRelease: the lock was held
// to the end and is released.
func (s *lockSession) Release(ctx context.Context) error {
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	s.stateMu.Lock()
	if s.released {
		err := s.releaseErr
		s.stateMu.Unlock()
		return err
	}
	s.released = true
	close(s.stop)
	if s.lostErr == nil {
		close(s.done)
	}
	s.stateMu.Unlock()
	s.wg.Wait()

	s.opMu.Lock()
	var unlocked bool
	err := s.conn.QueryRow(ctx, s.unlockSQL, s.unlockArgs...).Scan(&unlocked)
	if err == nil && !unlocked {
		err = fmt.Errorf("%w: %s: advisory lock was not held during release", ErrInvariantViolation, s.invariant)
	}
	closeErr := s.conn.Close(ctx)
	s.opMu.Unlock()
	if err == nil && closeErr != nil {
		closeErr = fmt.Errorf("%w: %s session: %w", ErrCloseAfterRelease, s.what, closeErr)
	}
	result := errors.Join(err, closeErr)
	s.stateMu.Lock()
	s.releaseErr = result
	s.stateMu.Unlock()
	return result
}

// readLockSessionIdentity reads the PID and backend start of the session
// behind conn, refusing with ErrSessionStartHidden when pg_stat_activity
// hides the start from the role the session runs as. label names the
// session in errors, such as "table lock session for app.orders". The
// refusal names the role the session logged in as and the one it runs as,
// since the remedy is a connection as the second or a grant to it.
func readLockSessionIdentity(ctx context.Context, conn *pgx.Conn, label string) (uint32, time.Time, error) {
	var pid uint32
	var backendStart *time.Time
	var sessionRole, currentRole string
	err := conn.QueryRow(ctx, `SELECT pg_catalog.pg_backend_pid(),
		(SELECT a.backend_start FROM pg_catalog.pg_stat_activity a WHERE a.pid OPERATOR(pg_catalog.=) pg_catalog.pg_backend_pid()),
		session_user, current_user`).Scan(&pid, &backendStart, &sessionRole, &currentRole)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read the %s: %w", label, err)
	}
	if backendStart == nil {
		return 0, time.Time{}, fmt.Errorf("%w: %s (backend %d) logged in as %q and runs as %q",
			ErrSessionStartHidden, label, pid, sessionRole, currentRole)
	}
	return pid, *backendStart, nil
}

package dbconn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The bounds of the run lock's wait between attempts: the first retry comes
// soon, so a holder that was about to finish costs little, and the backoff
// doubles up to a ceiling that keeps the attempts frequent enough to win a
// lock whose holders come and go.
const (
	runLockInitialBackoff = 50 * time.Millisecond
	runLockMaxBackoff     = time.Second
)

// maxRunLockHolders bounds how many holders a refusal or a confirmation
// reads, so a key held shared by many sessions cannot make the read
// unbounded. A refusal that reaches the bound names the first holders by
// PID.
const maxRunLockHolders = 32

// ErrRunLockLost reports that a run lock session lost its lock, or could not
// show it still held, while work it protected was running. Errors that carry
// it also match ErrInvariantViolation (LK-6), as a lost table lock does
// under LK-1: the run stops rather than go on unprotected.
var ErrRunLockLost = errors.New("run lock lost")

// ErrRunLockUnconfirmed reports that a connection confirming a run lock
// sees the key granted to a backend with the lock session's PID, but cannot
// read when that backend started, so it cannot tell the lock session from a
// backend of the same PID on another server. The lock is not known lost; the
// confirming role needs to see the session's start.
var ErrRunLockUnconfirmed = errors.New("run lock unconfirmed: the confirming role cannot read when the lock session started")

// RunLockMode is the mode in which a session holds a run lock's key, as
// pg_locks.mode reports it for an advisory lock.
type RunLockMode string

const (
	// RunLockModeExclusive is a key taken with pg_advisory_lock(bigint) or
	// pg_try_advisory_lock(bigint).
	RunLockModeExclusive RunLockMode = "ExclusiveLock"
	// RunLockModeShared is a key taken with pg_advisory_lock_shared(bigint)
	// or pg_try_advisory_lock_shared(bigint).
	RunLockModeShared RunLockMode = "ShareLock"
)

// RunLockHolder is one session granted a run lock's key, as pg_locks joined
// to pg_stat_activity reports it. ApplicationName is empty when the session
// set none or pg_stat_activity hides it from the connected role, and
// BackendStart is zero when it hides the start. PID is zero for a prepared
// transaction, which holds a lock without a backend.
type RunLockHolder struct {
	PID             uint32
	ApplicationName string
	Mode            RunLockMode
	BackendStart    time.Time
}

// RunLockHeldError reports that AcquireRunLock waited its whole budget and
// other sessions still held the key, exclusively or shared, so nothing was
// taken. Holders names them as the catalog reported them at the end of the
// wait; it is empty when they let go between the last attempt and that
// read, or when the read failed, which LookupErr then carries.
type RunLockHeldError struct {
	Key       int64
	Waited    time.Duration
	Holders   []RunLockHolder
	LookupErr error
}

func (e *RunLockHeldError) Error() string {
	name := RunLockName(e.Key)
	if e.LookupErr != nil {
		return fmt.Sprintf("%s was held by another session for the whole %s wait, and its holders could not be read: %v", name, e.Waited, e.LookupErr)
	}
	if len(e.Holders) == 0 {
		return fmt.Sprintf("%s was held by another session for the whole %s wait; no holder was found when the holders were read", name, e.Waited)
	}
	return fmt.Sprintf("%s is still held after a %s wait %s", name, e.Waited, DescribeRunLockHolders(e.Holders))
}

// RunLockName renders a run lock's key for messages, in decimal and in the
// hexadecimal a caller often names it by.
func RunLockName(key int64) string {
	return fmt.Sprintf("run lock %d (%#x)", key, key)
}

// DescribeRunLockHolders renders holders as "by backend PID (application_name
// "...", mode)", joined by commas.
func DescribeRunLockHolders(holders []RunLockHolder) string {
	parts := make([]string, 0, len(holders))
	for _, h := range holders {
		who := fmt.Sprintf("backend %d", h.PID)
		if h.PID == 0 {
			who = "a prepared transaction"
		}
		if h.ApplicationName != "" {
			parts = append(parts, fmt.Sprintf("%s (application_name %q, %s)", who, h.ApplicationName, h.Mode))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", who, h.Mode))
	}
	return "by " + strings.Join(parts, ", ")
}

// RunLockOptions configures AcquireRunLock.
type RunLockOptions struct {
	// Wait is how long acquisition keeps retrying a key other sessions hold
	// before it refuses with a RunLockHeldError. Zero makes one attempt.
	Wait time.Duration
	// Keepalive is the interval between lock confirmations, as
	// WithTableLockKeepalive describes it; zero takes the table lock's
	// default.
	Keepalive time.Duration
	// Logger, when set, gets one Info line the first time an attempt finds
	// the key held while the wait goes on, naming the holders, so a wait is
	// not silent. Nil logs nothing.
	Logger *slog.Logger
}

// RunLockSession owns the dedicated PostgreSQL session holding a
// caller-named advisory lock exclusively for a whole run (LK-6). Its
// keepalive, loss signal, Bind, and Release are the table lock session's.
type RunLockSession struct {
	lockSession
	key int64
}

// Key returns the run lock's key.
func (s *RunLockSession) Key() int64 { return s.key }

// AcquireRunLock opens a dedicated, non-recycling connection, proves it
// keeps one server session, and takes key exclusively with the
// single-bigint advisory lock, the form an application holding the same
// bigint with pg_advisory_lock or pg_advisory_lock_shared uses. The
// two-argument form the table locks use is a separate key space and never
// conflicts with it.
//
// A held key is waited for by retrying pg_try_advisory_lock with backoff
// until opts.Wait runs out, never by blocking in pg_advisory_lock: a backend
// blocked in that statement holds a snapshot for the whole wait, which a
// concurrent index build in the same database waits out. A key still held
// at the end of the wait is a RunLockHeldError naming its holders, and
// nothing is taken. A session that cannot read its own backend start is
// refused with ErrSessionStartHidden before the key is tried. ctx bounds
// acquisition only; Release or detected lock loss ends the acquired session.
func AcquireRunLock(ctx context.Context, cfg Config, key int64, opts RunLockOptions) (*RunLockSession, error) {
	if opts.Wait < 0 {
		return nil, fmt.Errorf("%w: LK-6: run lock wait must not be negative, got %s", ErrInvariantViolation, opts.Wait)
	}
	if opts.Keepalive < 0 {
		return nil, fmt.Errorf("%w: LK-6: run lock keepalive must not be negative, got %s", ErrInvariantViolation, opts.Keepalive)
	}
	keepalive := opts.Keepalive
	if keepalive == 0 {
		keepalive = defaultTableLockKeepalive
	}
	name := RunLockName(key)

	// INV: LK-6 — the run lock is held on a dedicated connection proven to
	// keep one server session, exactly as LK-1 holds a table lock, so no
	// pool recycler or transaction-mode pooler can drop it unseen.
	conn, pc, err := connectDedicated(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("%s session: %w", name, err)
	}
	if err := proveAffinityOn(ctx, conn, pc); err != nil {
		return nil, errors.Join(fmt.Errorf("prove %s session affinity: %w", name, err), conn.Close(ctx))
	}
	pid, backendStart, err := readLockSessionIdentity(ctx, conn, name+" session")
	if err != nil {
		return nil, errors.Join(err, conn.Close(ctx))
	}
	ref := singleAdvisoryLock(key)
	firstMiss := func() { logRunLockWait(ctx, conn, ref, key, opts) }
	held, waited, err := tryRunLockWithin(ctx, conn, key, opts.Wait, firstMiss)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("acquire %s: %w", name, err), conn.Close(ctx))
	}
	if !held {
		heldErr := &RunLockHeldError{Key: key, Waited: waited}
		heldErr.Holders, heldErr.LookupErr = lookupRunLockHolders(ctx, conn, ref)
		return nil, errors.Join(heldErr, conn.Close(ctx))
	}
	// INV: LK-6 — acquisition is not a grant until this same connection can
	// observe the session-scoped lock it reported taking.
	confirmed, err := sessionHoldsAdvisoryLock(ctx, conn, ref)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("confirm acquired %s: %w", name, err), conn.Close(ctx))
	}
	if !confirmed {
		return nil, errors.Join(fmt.Errorf("%w: LK-6: acquired %s is not held by its session", ErrInvariantViolation, name), conn.Close(ctx))
	}
	s := &RunLockSession{
		lockSession: lockSession{
			what: name, invariant: "LK-6", lostSentinel: ErrRunLockLost, ref: ref,
			unlockSQL: "SELECT pg_advisory_unlock($1::pg_catalog.int8)", unlockArgs: []any{key},
			pid: pid, backendStart: backendStart, conn: conn,
		},
		key: key,
	}
	s.startMonitor(ctx, keepalive)
	return s, nil
}

// tryRunLockWithin attempts key until it is taken or wait has passed, with a
// last attempt at the end of the wait, and reports whether it was taken and
// how long it waited. Every attempt is one short statement, so the session
// holds no snapshot between attempts. firstMiss runs once, after the first
// attempt that finds the key held when the wait goes on past it.
func tryRunLockWithin(ctx context.Context, conn *pgx.Conn, key int64, wait time.Duration, firstMiss func()) (held bool, waited time.Duration, err error) {
	start := time.Now()
	deadline := start.Add(wait)
	backoff := runLockInitialBackoff
	for {
		// INV: LK-6 — never pg_advisory_lock: a statement blocked on the key
		// would hold its snapshot for the whole wait.
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::pg_catalog.int8)", key).Scan(&held); err != nil {
			return false, time.Since(start), err
		}
		if held {
			return true, time.Since(start), nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, time.Since(start), nil
		}
		if firstMiss != nil {
			firstMiss()
			firstMiss = nil
		}
		timer := time.NewTimer(min(backoff, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, time.Since(start), ctx.Err()
		case <-timer.C:
		}
		backoff = min(2*backoff, runLockMaxBackoff)
	}
}

// logRunLockWait tells opts.Logger, when set, that key is held and the
// acquisition will keep retrying it for opts.Wait, naming the holders.
func logRunLockWait(ctx context.Context, conn *pgx.Conn, ref advisoryLockRef, key int64, opts RunLockOptions) {
	if opts.Logger == nil {
		return
	}
	holders, err := lookupRunLockHolders(ctx, conn, ref)
	if err != nil {
		opts.Logger.Info("run lock is held by another session; retrying until the wait ends",
			"key", key, "wait", opts.Wait, "holders_error", err.Error())
		return
	}
	opts.Logger.Info("run lock is held by another session; retrying until the wait ends",
		"key", key, "wait", opts.Wait, "holders", DescribeRunLockHolders(holders))
}

// runLockHoldersSQL reads every session granted the single-bigint advisory
// lock ($1 classid, $2 objid, as singleAdvisoryLock splits the key) in the
// connection's own database, in either mode. Like tableLockHolderSQL it runs
// on a caller's pool as well as on the lock session, so every relation,
// function, cast, and operator is spelled through pg_catalog (CO-9), and the
// database and granted predicates keep a lock in another database and a
// session queued for the key out of the answer.
// INV: CO-9
const runLockHoldersSQL = `SELECT COALESCE(l.pid, 0), COALESCE(a.application_name, ''), l.mode, a.backend_start
	  FROM pg_catalog.pg_locks l
	  LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid OPERATOR(pg_catalog.=) l.pid
	 WHERE l.locktype OPERATOR(pg_catalog.=) 'advisory'
	   AND l.granted
	   AND l.database OPERATOR(pg_catalog.=) (SELECT d.oid FROM pg_catalog.pg_database d
	                                           WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
	   AND l.objsubid OPERATOR(pg_catalog.=) 1
	   AND l.classid::pg_catalog.int8 OPERATOR(pg_catalog.=) $1
	   AND l.objid::pg_catalog.int8 OPERATOR(pg_catalog.=) $2
	 ORDER BY l.pid
	 LIMIT $3`

// lookupRunLockHolders reads the holders of ref on conn's connection, scoped
// to conn's own database, at most maxRunLockHolders of them.
func lookupRunLockHolders(ctx context.Context, conn Querier, ref advisoryLockRef) ([]RunLockHolder, error) {
	rows, err := conn.Query(ctx, runLockHoldersSQL, ref.classID, ref.objID, maxRunLockHolders)
	if err != nil {
		return nil, fmt.Errorf("read the run lock holders from pg_locks: %w", err)
	}
	holders, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RunLockHolder, error) {
		var h RunLockHolder
		var pid int32
		var mode string
		var backendStart *time.Time
		if err := row.Scan(&pid, &h.ApplicationName, &mode, &backendStart); err != nil {
			return RunLockHolder{}, err
		}
		h.PID = uint32(pid)
		h.Mode = RunLockMode(mode)
		if backendStart != nil {
			h.BackendStart = *backendStart
		}
		return h, nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the run lock holders from pg_locks: %w", err)
	}
	return holders, nil
}

// Confirm re-asserts the run lock from another connection, such as the pool
// a run's next step is about to use: pg_locks, read in that connection's
// database, must show the key granted exclusively to this session's own
// backend, matched by PID and backend start together, since a PID is unique
// only within one server. It is the run's guard between steps, beside the keepalive and
// Bind, and the proof, after acquisition, that the lock session reaches the
// database the run works in, since an advisory lock excludes only sessions
// of its own database.
//
// A lock already reported lost, not held, or held by any other backend is
// an error matching ErrInvariantViolation and ErrRunLockLost (LK-6). A
// holder with the session's PID whose start conn cannot read is
// ErrRunLockUnconfirmed. A lookup that got no answer from the server
// matches none of them.
func (s *RunLockSession) Confirm(ctx context.Context, conn Querier) error {
	name := RunLockName(s.key)
	if lost := s.Err(); lost != nil {
		// INV: LK-6 — a recorded loss already carries ErrRunLockLost and
		// ErrInvariantViolation.
		return fmt.Errorf("confirm %s: %w", name, lost)
	}
	holders, err := lookupRunLockHolders(ctx, conn, s.ref)
	if err != nil {
		return fmt.Errorf("confirm %s: %w", name, err)
	}
	if holdsExclusively(holders, s.pid) {
		return s.confirmStart(holders[0], name)
	}
	// INV: LK-6
	if len(holders) == 0 {
		return fmt.Errorf("%w (LK-6): %w: no session in this database holds %s, which backend %d took",
			ErrInvariantViolation, ErrRunLockLost, name, s.pid)
	}
	return fmt.Errorf("%w (LK-6): %w: %s, which backend %d took, is held %s",
		ErrInvariantViolation, ErrRunLockLost, name, s.pid, DescribeRunLockHolders(holders))
}

// holdsExclusively reports whether holders is exactly pid's exclusive grant.
func holdsExclusively(holders []RunLockHolder, pid uint32) bool {
	if len(holders) != 1 {
		return false
	}
	return holders[0].PID == pid && holders[0].Mode == RunLockModeExclusive
}

// confirmStart checks that holder, granted the key with the session's PID,
// is the session itself: a backend of that PID that started at another time
// is a session on another server, reached by a connection that does not
// share the lock session's server.
func (s *RunLockSession) confirmStart(holder RunLockHolder, name string) error {
	if holder.BackendStart.IsZero() {
		return fmt.Errorf("%w: backend %d holds %s; connect as the role the lock session uses, or grant the confirming role pg_read_all_stats",
			ErrRunLockUnconfirmed, holder.PID, name)
	}
	if !holder.BackendStart.Equal(s.backendStart) {
		// INV: LK-6
		return fmt.Errorf("%w (LK-6): %w: backend %d holds %s but started at %s, and the lock session started at %s; the two connections reach different servers",
			ErrInvariantViolation, ErrRunLockLost, holder.PID, name,
			holder.BackendStart.Format(time.RFC3339Nano), s.backendStart.Format(time.RFC3339Nano))
	}
	return nil
}

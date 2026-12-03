package dbconn

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const defaultTableLockKeepalive = 10 * time.Second

// TableLockClassID is the high half of every pg-sprite table lock. The
// two-argument advisory lock form puts it in pg_locks.classid, which gives
// pg-sprite a keyspace of its own inside the database's shared advisory
// keyspace: an unrelated application's single-argument key can never equal
// a table lock, so a spurious contention refusal can only come from two
// tables whose names hash alike. The value spells "pgsp".
const TableLockClassID int32 = 0x70677370

// tableLockObjIDSQL derives the low half of a table lock's key on the server
// from the bound schema ($1) and table ($2). quote_ident makes the input
// unambiguous — schema "odd.schema" with table "t" and schema "odd" with
// table "schema.t" render differently — and it is the form an operator can
// paste into a runbook query. hashtext is a property of the server rather
// than of the string, so the key is reproducible only by asking the same
// server, which is why it is never derived client-side. LookupTableLockHolder
// runs it on a caller's connection, whose search_path pg-sprite did not set,
// so every function and operator is spelled through pg_catalog (CO-9).
const tableLockObjIDSQL = "pg_catalog.hashtext(pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2))"

// ErrInvariantViolation is returned when a dbconn proof cannot be constructed safely.
var ErrInvariantViolation = errors.New("invariant violation")

// ErrTableLockLost reports that a table lock session lost its lock while
// work it protected was running. An engine stage wraps it, alongside
// ErrInvariantViolation, into the LK-1 error it returns for the loss, so a
// caller can tell the loss — stop, reacquire, resume from the checkpoint —
// from a breach that must fail closed, without reading the message.
var ErrTableLockLost = errors.New("table lock lost")

// ErrSessionStartHidden reports that the table lock session cannot read its
// own backend start from pg_stat_activity. PostgreSQL shows a session's
// start only to a current role with the privileges of the role the session
// logged in as, or of pg_read_all_stats, so a connection that logs in as
// one role and runs as another (the role connection parameter, or SET ROLE)
// reads its own start as NULL. A table lock session is identified from
// other connections by its PID and start together, so AcquireTableLock
// refuses such a session before it takes the lock. A caller that identifies
// its own sessions by PID and start the same way returns it for a session
// of its own that cannot read its start.
var ErrSessionStartHidden = errors.New("the session cannot read when it started; " +
	"connect as the role it runs as directly instead of switching to it, or grant that role pg_read_all_stats, " +
	"which also lets it read every session's query text and statistics across the cluster")

// TableLockKey is the (classid, objid) pair pg_locks reports for a table
// lock, as PostgreSQL's two-argument advisory lock functions take it.
type TableLockKey struct {
	ClassID int32
	ObjID   int32
}

// TableLockHolder describes the session holding a table lock, as pg_locks
// joined to pg_stat_activity reports it. ApplicationName and State are
// empty, and BackendStart zero, when pg_stat_activity hides the session's
// details from the connected role.
type TableLockHolder struct {
	PID             uint32
	ApplicationName string
	BackendStart    time.Time
	State           string
}

// TableLockHeldError reports that AcquireTableLock was refused because
// another session holds a table's advisory lock: nothing was taken, so the
// caller may retry once the holder ends. A session that took the lock and
// then sees another backend holding it is TableLockHeldElsewhereError
// instead. Holder names that session when the catalog answered the lookup;
// its zero value means the lock was released again before the lookup ran,
// or the lookup itself failed (the failure is joined to this error).
type TableLockHeldError struct {
	Schema string
	Table  string
	Holder TableLockHolder
}

func (e *TableLockHeldError) Error() string {
	msg := fmt.Sprintf("table lock is already held for %s", tableLockQualifiedName(e.Schema, e.Table))
	if e.Holder.PID == 0 {
		return msg
	}
	return msg + " " + describeTableLockHolder(e.Holder)
}

// describeTableLockHolder renders a known holder as "by backend PID",
// followed by its application_name and connect time when the catalog showed
// them.
func describeTableLockHolder(holder TableLockHolder) string {
	msg := fmt.Sprintf("by backend %d", holder.PID)
	if holder.ApplicationName != "" {
		msg += fmt.Sprintf(" (application_name %q", holder.ApplicationName)
		if !holder.BackendStart.IsZero() {
			msg += fmt.Sprintf(", connected since %s", holder.BackendStart.UTC().Format(time.RFC3339))
		}
		msg += ")"
	}
	return msg
}

// TableLock proves this process holds LK-1's per-table advisory lock on a
// dedicated session. Its zero value is forgeable; consumers must reject it
// when Table is empty.
type TableLock struct {
	schema, table string
	key           TableLockKey
}

// Schema returns the locked table's schema.
func (l TableLock) Schema() string { return l.schema }

// Table returns the locked table name.
func (l TableLock) Table() string { return l.table }

// Key returns the advisory lock key as pg_locks reports it.
func (l TableLock) Key() TableLockKey { return l.key }

// TableLockOption configures lock-session monitoring.
type TableLockOption func(*tableLockOptions) error

type tableLockOptions struct {
	keepalive time.Duration
}

// WithTableLockKeepalive sets the interval between lock confirmations. Each
// confirmation is bounded by the same interval, so a lost lock is reported
// on Done within two intervals of the loss. The interval must also stay
// under any idle_session_timeout the server enforces, since the
// confirmation traffic is what keeps the dedicated session from being idle.
func WithTableLockKeepalive(interval time.Duration) TableLockOption {
	return func(opts *tableLockOptions) error {
		if interval <= 0 {
			return fmt.Errorf("%w: LK-1: keepalive interval must be positive", ErrInvariantViolation)
		}
		opts.keepalive = interval
		return nil
	}
}

// TableLockSession owns the dedicated PostgreSQL session carrying a TableLock.
type TableLockSession struct {
	lock TableLock
	pid  uint32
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

// AcquireTableLock opens a dedicated, non-recycling connection, proves it
// keeps one server session, and tries to acquire the per-table advisory
// lock. It never retries a held lock: contention returns a
// TableLockHeldError naming the holder when the catalog reports one, and
// the ordering policy for a plan that touches several tables belongs to the
// caller. A session that cannot read its own backend start is refused with
// ErrSessionStartHidden before the lock is taken. ctx bounds acquisition
// only; Release or detected lock loss ends the acquired session. schema and
// table must be catalog names as stored, including case, rather than
// unquoted SQL identifiers that PostgreSQL has not yet folded.
func AcquireTableLock(ctx context.Context, cfg Config, schema, table string, options ...TableLockOption) (*TableLockSession, error) {
	if schema == "" || table == "" {
		return nil, fmt.Errorf("%w: LK-1: table lock requires non-empty schema and table", ErrInvariantViolation)
	}
	opts := tableLockOptions{keepalive: defaultTableLockKeepalive}
	for _, option := range options {
		if option == nil {
			return nil, fmt.Errorf("%w: LK-1: nil table lock option", ErrInvariantViolation)
		}
		if err := option(&opts); err != nil {
			return nil, err
		}
	}

	// INV: LK-1 — a bare dedicated connection has no pool lifetime or idle
	// recycler that can silently replace the session carrying the lock. It
	// is prepared exactly like a pooled one, with session bounds and a
	// catalog-first search_path.
	conn, pc, err := connectDedicated(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("table lock session: %w", err)
	}
	// INV: LK-1 — a session-scoped lock is exclusive only on a connection
	// that keeps one server session. The proof runs before the lock is
	// taken: a refusal after taking it would strand a real lock on a
	// backend this client can no longer address.
	if err := proveAffinityOn(ctx, conn, pc); err != nil {
		return nil, errors.Join(fmt.Errorf("prove table lock session affinity: %w", err), conn.Close(ctx))
	}

	qualified := tableLockQualifiedName(schema, table)
	// INV: LK-1 — the session's PID and backend start are what identify it
	// from any other connection, so both are read before the lock is taken:
	// a session that cannot read its own start is refused holding nothing.
	pid, backendStart, err := readTableLockSessionIdentity(ctx, conn, qualified)
	if err != nil {
		return nil, errors.Join(err, conn.Close(ctx))
	}
	var objID int32
	var held bool
	// INV: LK-1 — the server derives and attempts the key atomically on the
	// dedicated session, so no unprotected window follows a client-side hash.
	err = conn.QueryRow(ctx, `SELECT `+tableLockObjIDSQL+`,
		pg_try_advisory_lock($3, `+tableLockObjIDSQL+`)`,
		schema, table, TableLockClassID).Scan(&objID, &held)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("acquire table lock for %s: %w", qualified, err), conn.Close(ctx))
	}
	key := TableLockKey{ClassID: TableLockClassID, ObjID: objID}
	if !held {
		heldErr := &TableLockHeldError{Schema: schema, Table: table}
		holder, found, lookupErr := lookupTableLockHolder(ctx, conn, key)
		if found {
			heldErr.Holder = holder
		}
		return nil, errors.Join(heldErr, lookupErr, conn.Close(ctx))
	}
	// INV: LK-1 — acquisition is not a grant until this same connection can
	// observe the session-scoped lock it reported taking.
	confirmed, err := sessionHoldsAdvisoryLock(ctx, conn, pairAdvisoryLock(key))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("confirm acquired table lock for %s: %w", qualified, err), conn.Close(ctx))
	}
	if !confirmed {
		return nil, errors.Join(fmt.Errorf("%w: LK-1: acquired table lock for %s is not held by its session", ErrInvariantViolation, qualified), conn.Close(ctx))
	}

	s := &TableLockSession{
		lock: TableLock{schema: schema, table: table, key: key}, pid: pid, backendStart: backendStart, conn: conn,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	s.wg.Go(func() { s.monitor(context.WithoutCancel(ctx), opts) })
	return s, nil
}

// LookupTableLockHolder reports the session holding a table's lock without
// taking it, so a read-only surface can answer "who holds this table" from
// any connection to the table's database. found is false when nobody holds
// the lock there; a lock held in another database of the same server is not
// reported, because it excludes no run on this one.
func LookupTableLockHolder(ctx context.Context, conn AdvisoryLockHolder, schema, table string) (holder TableLockHolder, found bool, err error) {
	if schema == "" || table == "" {
		return TableLockHolder{}, false, fmt.Errorf("%w: LK-1: table lock lookup requires non-empty schema and table", ErrInvariantViolation)
	}
	var objID int32
	if err := conn.QueryRow(ctx, "SELECT "+tableLockObjIDSQL, schema, table).Scan(&objID); err != nil {
		return TableLockHolder{}, false, fmt.Errorf("derive table lock key for %s: %w", tableLockQualifiedName(schema, table), err)
	}
	return lookupTableLockHolder(ctx, conn, TableLockKey{ClassID: TableLockClassID, ObjID: objID})
}

// tableLockHolderSQL reads the session granted the advisory lock ($1
// objsubid, $2 classid, $3 objid, as advisoryLockRef holds them) in the
// connection's own database. It runs on whatever connection confirms the
// lock — Confirm's is a working transaction on the caller's pool, whose
// search_path pg-sprite did not set — so every relation, function, cast,
// and operator is spelled through pg_catalog, which it resolves whatever
// that path lists ahead of pg_catalog (CO-9). The checkpoint store's integration
// test runs it under a lookalike text =; the other spellings are pinned by
// TestAdvisoryLockReadsQualifyEveryRelationFunctionCastAndOperator.
//
// INV: LK-1 — the database predicate is what makes a confirmation from a
// working connection mean "held in the database this transaction writes
// to": without it, a lock session dialled into another database of the
// same server would confirm the lock it holds there. The granted predicate
// keeps a session queued in pg_advisory_lock on the key, which pg_locks
// lists with granted = false, from being read as the holder
// (TestTableLockConfirmIgnoresASessionWaitingForTheKey).
// INV: CO-9
const tableLockHolderSQL = `SELECT l.pid, COALESCE(a.application_name, ''), a.backend_start, COALESCE(a.state, '')
	  FROM pg_catalog.pg_locks l
	  LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid OPERATOR(pg_catalog.=) l.pid
	 WHERE l.locktype OPERATOR(pg_catalog.=) 'advisory'
	   AND l.granted
	   AND l.database OPERATOR(pg_catalog.=) (SELECT d.oid FROM pg_catalog.pg_database d
	                                           WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
	   AND l.objsubid OPERATOR(pg_catalog.=) $1
	   AND l.classid::pg_catalog.int8 OPERATOR(pg_catalog.=) $2
	   AND l.objid::pg_catalog.int8 OPERATOR(pg_catalog.=) $3
	 ORDER BY l.pid
	 LIMIT 1`

// lookupTableLockHolder reads the holder of key from pg_locks on conn's
// connection, scoped to conn's own database. pg_locks is cluster-wide and
// an advisory lock is per database, so the same key may be granted in
// several databases of one server at once; only the grant in the database
// conn is connected to is the lock on this table.
func lookupTableLockHolder(ctx context.Context, conn AdvisoryLockHolder, key TableLockKey) (holder TableLockHolder, found bool, err error) {
	ref := pairAdvisoryLock(key)
	var pid int32
	var backendStart *time.Time
	err = conn.QueryRow(ctx, tableLockHolderSQL, ref.objsubid, ref.classID, ref.objID).Scan(&pid, &holder.ApplicationName, &backendStart, &holder.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return TableLockHolder{}, false, nil
	}
	if err != nil {
		return TableLockHolder{}, false, fmt.Errorf("read the table lock holder from pg_locks: %w", err)
	}
	holder.PID = uint32(pid)
	if backendStart != nil {
		holder.BackendStart = *backendStart
	}
	return holder, true, nil
}

// tableLockQualifiedName renders schema.table for messages. It is not the
// lock key's input; the server derives that from the quoted identifiers.
func tableLockQualifiedName(schema, table string) string { return schema + "." + table }

// readTableLockSessionIdentity reads the PID and backend start of the
// session behind conn, refusing with ErrSessionStartHidden when
// pg_stat_activity hides the start from the role the session runs as. The
// refusal names the role the session logged in as and the one it runs as,
// since the remedy is a connection as the second or a grant to it.
func readTableLockSessionIdentity(ctx context.Context, conn *pgx.Conn, qualified string) (uint32, time.Time, error) {
	var pid uint32
	var backendStart *time.Time
	var sessionRole, currentRole string
	err := conn.QueryRow(ctx, `SELECT pg_catalog.pg_backend_pid(),
		(SELECT a.backend_start FROM pg_catalog.pg_stat_activity a WHERE a.pid OPERATOR(pg_catalog.=) pg_catalog.pg_backend_pid()),
		session_user, current_user`).Scan(&pid, &backendStart, &sessionRole, &currentRole)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read the table lock session for %s: %w", qualified, err)
	}
	if backendStart == nil {
		return 0, time.Time{}, fmt.Errorf("%w: table lock session for %s (backend %d) logged in as %q and runs as %q",
			ErrSessionStartHidden, qualified, pid, sessionRole, currentRole)
	}
	return pid, *backendStart, nil
}

func (s *TableLockSession) monitor(ctx context.Context, opts tableLockOptions) {
	ticker := time.NewTicker(opts.keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, opts.keepalive)
			s.opMu.Lock()
			held, err := sessionHoldsAdvisoryLock(checkCtx, s.conn, pairAdvisoryLock(s.lock.key))
			s.opMu.Unlock()
			cancel()
			if err != nil {
				// INV: LK-1 — an unconfirmable dedicated session is lock loss.
				s.markLost(fmt.Errorf("table lock keepalive: %w", err))
				s.closeAfterLoss(ctx)
				return
			}
			if !held {
				// INV: LK-1 — a responsive session without its lock is lock loss.
				s.markLost(fmt.Errorf("%w: LK-1: table lock is no longer held by its session", ErrInvariantViolation))
				s.closeAfterLoss(ctx)
				return
			}
		}
	}
}

func (s *TableLockSession) closeAfterLoss(parent context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), DefaultConnectTimeout)
	defer cancel()
	s.opMu.Lock()
	err := s.conn.Close(ctx)
	s.opMu.Unlock()
	if err != nil {
		s.stateMu.Lock()
		s.lostErr = errors.Join(s.lostErr, fmt.Errorf("close lost table lock session: %w", err))
		s.stateMu.Unlock()
	}
}

func (s *TableLockSession) markLost(err error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.lostErr != nil || s.released {
		return
	}
	s.lostErr = err
	close(s.done)
}

// Lock returns the proof carried by this session.
func (s *TableLockSession) Lock() TableLock { return s.lock }

// BackendPID returns the dedicated session's backend PID.
func (s *TableLockSession) BackendPID() uint32 { return s.pid }

// BackendStart returns when the dedicated session's backend started, as
// pg_stat_activity reports it. A PID is unique only within one server, so a
// caller proving from another connection that it reaches the lock's server
// matches the holder's PID and BackendStart together.
func (s *TableLockSession) BackendStart() time.Time { return s.backendStart }

// Bind derives a context from parent that is also cancelled when this
// session ends: with Err as the cause when the lock is lost, and with
// context.Canceled on Release. Work the lock protects runs under the
// returned context so a lost lock cancels every statement in flight instead
// of relying on the caller to watch Done. The returned stop function ends
// the watcher and cancels the context; callers defer it.
func (s *TableLockSession) Bind(parent context.Context) (context.Context, context.CancelFunc) {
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
func (s *TableLockSession) Done() <-chan struct{} { return s.done }

// Err returns nil while held or after a clean release, and the reason after loss.
func (s *TableLockSession) Err() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.lostErr
}

// Release unlocks and closes the dedicated session. Calls after the first
// return the first call's result.
func (s *TableLockSession) Release(ctx context.Context) error {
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
	err := s.conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1, $2)", s.lock.key.ClassID, s.lock.key.ObjID).Scan(&unlocked)
	if err == nil && !unlocked {
		err = fmt.Errorf("%w: LK-1: advisory lock was not held during release", ErrInvariantViolation)
	}
	closeErr := s.conn.Close(ctx)
	s.opMu.Unlock()
	result := errors.Join(err, closeErr)
	s.stateMu.Lock()
	s.releaseErr = result
	s.stateMu.Unlock()
	return result
}

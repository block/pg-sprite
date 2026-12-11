package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// lockHolderSampleGap is how far apart two reads of a table's lock holders
// are taken. A transaction seen holding a lock in both reads has held it at
// least this long, so an attempt entering the lock queue now would wait on
// it, and every session that touches the table after the attempt would queue
// behind the attempt for as long. A transaction that commits within the gap
// is the ordinary traffic a lock budget exists to absorb.
const lockHolderSampleGap = 200 * time.Millisecond

// lockHolderReadReserve is the part of the wait kept back from its last
// sleep for the read of the lock holders that follows it.
const lockHolderReadReserve = 50 * time.Millisecond

// DefaultHolderWait is the longest DefaultRetryPolicy waits outside the lock
// queue for a transaction holding a lock that reads or writes take on the
// table. It is long enough for a slow report or a batch job's transaction to
// finish, and short enough that a step held up by an idle-in-transaction
// session ends quickly with a *LingeringHolderError naming that session,
// without ever requesting its lock.
const DefaultHolderWait = 30 * time.Second

// readLockModes and writeLockModes are the table lock modes, as pg_locks
// names them, that application reads (SELECT, SELECT ... FOR UPDATE) and
// writes (INSERT, UPDATE, DELETE, MERGE) take. Only these holders are waited
// out: a transaction holding a stronger mode is another schema change or
// maintenance command, which waiting cannot outlast, and autovacuum gives way
// to a lock request on its own.
func readLockModes() []string  { return []string{"AccessShareLock", "RowShareLock"} }
func writeLockModes() []string { return []string{"RowExclusiveLock"} }

// readAndWriteLockModes are the modes ACCESS EXCLUSIVE conflicts with among
// those reads and writes take.
func readAndWriteLockModes() []string { return append(readLockModes(), writeLockModes()...) }

// lockedTable is one table a step locks and the holders' modes that conflict
// with the lock it takes there.
type lockedTable struct {
	schema, table string
	// descendants is set when the step also locks the table's partitions
	// and inheritance children.
	descendants bool
	modes       []string
	// partitionModes, when set, are the conflicting modes on the table's
	// partitions and inheritance children, where the step takes a stronger
	// lock than on the table itself; modes then hold for the table alone.
	// Nil when the step locks them alike.
	partitionModes []string
}

// nativeLockedTables reads, from the statement, the tables a native step
// locks and which holders conflict on each.
//
// An ALTER TABLE whose every subcommand takes only SHARE UPDATE EXCLUSIVE,
// such as VALIDATE CONSTRAINT, conflicts with no read or write and waits on
// nothing. One that only adds foreign keys takes SHARE ROW EXCLUSIVE, which
// conflicts with writes alone. Every other statement is treated as taking
// ACCESS EXCLUSIVE, so the wait can be longer than it needs to be, never
// shorter. An ALTER TABLE that names its table with ONLY locks that table
// alone; any other statement locks the descendants too. A foreign key the
// statement adds also takes SHARE ROW EXCLUSIVE on the table it references,
// resolved in schema when the statement leaves it unqualified, as the
// attempt's search_path does.
func nativeLockedTables(st statement.Statement, schema, table string) ([]lockedTable, error) {
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the locks %q takes: %w", st.SQL(), err)
	}
	target := lockedTable{schema: schema, table: table, descendants: true, modes: readAndWriteLockModes()}
	if len(ops) > 0 {
		shareUpdateExclusiveOnly, foreignKeysOnly, only := true, true, true
		for _, op := range ops {
			shareUpdateExclusiveOnly = shareUpdateExclusiveOnly && op.TakesShareUpdateExclusiveOnly()
			foreignKeysOnly = foreignKeysOnly && op.Kind == statement.OpAddConstraint && op.Constraint == statement.ConstraintForeignKey
			only = only && op.Only
		}
		if shareUpdateExclusiveOnly {
			return nil, nil
		}
		if foreignKeysOnly {
			target.modes = writeLockModes()
		}
		target.descendants = !only
	}
	return withReferencedTables(st, schema, []lockedTable{target})
}

// withReferencedTables adds the tables the statement's foreign keys
// reference, other than those already listed, each waited on for writers.
func withReferencedTables(st statement.Statement, schema string, tables []lockedTable) ([]lockedTable, error) {
	refs, err := statement.ForeignKeyReferencedTables(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the tables %q references: %w", st.SQL(), err)
	}
	for _, ref := range refs {
		if ref.Schema == "" {
			ref.Schema = schema
		}
		listed := slices.ContainsFunc(tables, func(t lockedTable) bool { return t.schema == ref.Schema && t.table == ref.Name })
		if !listed {
			tables = append(tables, lockedTable{schema: ref.Schema, table: ref.Name, descendants: true, modes: writeLockModes()})
		}
	}
	return tables, nil
}

// withDroppedForeignKeyTables adds the table each foreign key the statement
// drops from schema.table references, other than those already listed. The
// statement names only the constraint, so the referenced table is read from
// the catalog. Dropping a foreign key takes ACCESS EXCLUSIVE on the table it
// references, so the step waits there for readers and writers too.
func withDroppedForeignKeyTables(ctx context.Context, q dbconn.Querier, st statement.Statement, schema, table string, tables []lockedTable) ([]lockedTable, error) {
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the constraints %q drops: %w", st.SQL(), err)
	}
	var dropped []string
	for _, op := range ops {
		if op.Kind == statement.OpDropConstraint {
			dropped = append(dropped, op.Name)
		}
	}
	if len(dropped) == 0 {
		return tables, nil
	}
	// INV: CO-9 — every relation and operator is pg_catalog-qualified.
	rows, err := q.Query(ctx, `
		SELECT refn.nspname, ref.relname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid OPERATOR(pg_catalog.=) con.conrelid
		JOIN pg_catalog.pg_namespace reln ON reln.oid OPERATOR(pg_catalog.=) rel.relnamespace
		JOIN pg_catalog.pg_class ref ON ref.oid OPERATOR(pg_catalog.=) con.confrelid
		JOIN pg_catalog.pg_namespace refn ON refn.oid OPERATOR(pg_catalog.=) ref.relnamespace
		WHERE con.contype OPERATOR(pg_catalog.=) 'f'
		      AND reln.nspname OPERATOR(pg_catalog.=) $1 AND rel.relname OPERATOR(pg_catalog.=) $2
		      AND con.conname OPERATOR(pg_catalog.=) ANY ($3::pg_catalog.text[])
		ORDER BY refn.nspname, ref.relname`, schema, table, dropped)
	if err != nil {
		return nil, fmt.Errorf("read the tables the foreign keys %q drops reference: %w", st.SQL(), err)
	}
	defer rows.Close()
	for rows.Next() {
		var refSchema, refTable string
		if err := rows.Scan(&refSchema, &refTable); err != nil {
			return nil, fmt.Errorf("read a table the foreign keys %q drops reference: %w", st.SQL(), err)
		}
		listed := slices.ContainsFunc(tables, func(t lockedTable) bool { return t.schema == refSchema && t.table == refTable })
		if !listed {
			tables = append(tables, lockedTable{schema: refSchema, table: refTable, descendants: true, modes: readAndWriteLockModes()})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the tables the foreign keys %q drops reference: %w", st.SQL(), err)
	}
	return tables, nil
}

// lockHolder is one transaction holding a conflicting lock.
type lockHolder struct {
	pid   int32
	table string
	// since is the wait elapsed when the transaction was first seen.
	since time.Duration
}

// holderWaitOutcome is how a wait outside the lock queue ended.
type holderWaitOutcome struct {
	// exhausted is set when a holder was still holding its lock once the
	// limit ran out, and holder names the one that had held it longest.
	exhausted bool
	holder    lockHolder
	waited    time.Duration
}

// holderWaitClock is the time source a wait measures itself against.
type holderWaitClock struct {
	now   func() time.Time
	sleep sleepFunc
}

// systemHolderWaitClock is the wall clock and a context-aware sleep.
func systemHolderWaitClock() holderWaitClock {
	return holderWaitClock{now: time.Now, sleep: sleepContext}
}

// trackerHolderWaitReport publishes the wait on tracker, which may be nil.
func trackerHolderWaitReport(tracker *progress.Tracker) func(*progress.LockHolderWait) {
	return func(wait *progress.LockHolderWait) {
		if tracker != nil {
			tracker.SetLockHolderWait(wait)
		}
	}
}

// waitOutsideLockQueue returns once no transaction has held a conflicting
// lock on any of the tables, or on a descendant the step also locks, across
// two reads lockHolderSampleGap apart, or once one has for limit, and says
// which: the outcome is exhausted when a holder was still there at the limit,
// and awaitLockQueue turns that into the step's failure. A zero limit, or no
// tables, returns at once.
//
// While a holder lingers, report receives the holder that has held its lock
// longest and the time waited; it receives nil when the wait ends.
//
// One deadline bounds the whole wait, resolving the tables and every read of
// their holders included, and the last sleep ends lockHolderReadReserve
// before it, leaving time for the read that follows, so the wait never
// outlasts limit by more than one catalog round trip. The reads take no lock
// and use pg_locks alone, which every role can read in full, so the wait does
// not depend on the privilege to see other roles' sessions in
// pg_stat_activity. Every operator and function is qualified with
// pg_catalog, so a caller-owned pool whose search_path puts another schema
// first cannot hide a holder (CO-9). A prepared transaction has no session to
// finish it, so it is not waited on. A table the name no longer resolves to
// is skipped: the attempt that follows reports it.
func waitOutsideLockQueue(ctx context.Context, pool *pgxpool.Pool, tables []lockedTable, limit time.Duration, clock holderWaitClock, report func(*progress.LockHolderWait)) (holderWaitOutcome, error) {
	if limit == 0 || len(tables) == 0 {
		return holderWaitOutcome{}, nil
	}
	start := clock.now()
	remaining := func() time.Duration { return limit - clock.now().Sub(start) }
	reported := false
	defer func() {
		if reported {
			report(nil)
		}
	}()
	exhausted := func(oldest lockHolder) holderWaitOutcome {
		return holderWaitOutcome{exhausted: true, holder: oldest, waited: clock.now().Sub(start)}
	}
	// bounded runs one catalog read under the wait's remaining budget and
	// reports whether the budget, not the caller, ended it.
	bounded := func(read func(context.Context) error) (bool, error) {
		readCtx, cancel := context.WithTimeout(ctx, remaining())
		defer cancel()
		err := read(readCtx)
		if err != nil && ctx.Err() == nil && errors.Is(readCtx.Err(), context.DeadlineExceeded) {
			return true, nil
		}
		return false, err
	}

	relations := make(map[uint32]lockedTable)
	for _, t := range tables {
		timedOut, err := bounded(func(ctx context.Context) error {
			found, err := lockedRelations(ctx, pool, t.schema, t.table, t.descendants)
			for _, rel := range found {
				relations[rel.oid] = t.on(rel)
			}
			return err
		})
		if err != nil {
			return holderWaitOutcome{}, err
		}
		if timedOut {
			return exhausted(lockHolder{}), nil
		}
	}
	if len(relations) == 0 {
		return holderWaitOutcome{}, nil
	}
	sample := func() (map[string]lockHolder, bool, error) {
		var seen map[string]lockHolder
		timedOut, err := bounded(func(ctx context.Context) error {
			var err error
			seen, err = conflictingLockHolders(ctx, pool, relations)
			return err
		})
		if err != nil {
			return nil, false, fmt.Errorf("read lock holders on %s: %w", qualifiedName(tables[0].schema, tables[0].table), err)
		}
		return seen, timedOut, nil
	}

	holders, timedOut, err := sample()
	if err != nil {
		return holderWaitOutcome{}, err
	}
	if timedOut {
		return exhausted(lockHolder{}), nil
	}
	oldest := oldestHolder(holders)
	for len(holders) > 0 {
		// The sleep stops lockHolderReadReserve short of the deadline, so
		// the read after it has time to see whether the holder finished. A
		// read started with none of the wait left would always be cut off,
		// and a holder that committed during the last sleep would be
		// reported as lingering.
		left := remaining() - lockHolderReadReserve
		if left <= 0 {
			return exhausted(oldest), nil
		}
		if err := clock.sleep(ctx, min(lockHolderSampleGap, left)); err != nil {
			return holderWaitOutcome{}, err
		}
		waited := clock.now().Sub(start)
		seen, timedOut, err := sample()
		if err != nil {
			return holderWaitOutcome{}, err
		}
		if timedOut {
			return exhausted(oldest), nil
		}
		lingering := false
		next := make(map[string]lockHolder, len(seen))
		for vxid, holder := range seen {
			if earlier, held := holders[vxid]; held {
				holder.since = earlier.since
				lingering = true
			} else {
				holder.since = waited
			}
			next[vxid] = holder
		}
		if !lingering {
			return holderWaitOutcome{waited: waited}, nil
		}
		holders = next
		oldest = oldestHolder(holders)
		report(&progress.LockHolderWait{PID: uint32(oldest.pid), Table: oldest.table, Waited: waited, Limit: limit})
		reported = true
	}
	return holderWaitOutcome{waited: clock.now().Sub(start)}, nil
}

// LingeringHolderError reports that no gap in the locks that reads or
// writes take on a table the step locks appeared for the whole of
// RetryPolicy.HolderWait: one transaction kept such a lock, or
// transactions that each held one overlapped without a break, and PID is
// the one that had held its lock longest at the end. So the step ended
// without requesting its lock: an
// attempt queued behind that transaction would hold every later reader and
// writer of the table behind itself for its lock budget, and a transaction
// that outlasts the wait is not one the lock budget is there to absorb. The
// step did not take effect. Once no transaction holds a conflicting lock on
// the table, the step runs again unchanged.
type LingeringHolderError struct {
	// PID is the backend of the transaction that had held its lock longest
	// of those still holding one when the wait ran out.
	PID uint32
	// Table is the schema-qualified table it holds the lock on.
	Table string
	// Watched is how long the step waited, and every read of pg_locks in
	// that time found the lock held, by this transaction or by ones that
	// overlapped it. This transaction may have held it for only part of
	// that, or for far longer.
	Watched time.Duration
	// Overlapped is set when PID was not seen at the wait's first read:
	// transactions that overlapped without a break held the table, and PID
	// is the one holding it at the last read. When it is clear, PID held
	// the lock at every read.
	Overlapped bool
	// State is the backend's pg_stat_activity state, such as "idle in
	// transaction" or "active", and TransactionAge is how long its
	// transaction has been open. Both are empty when the role cannot see
	// that session, the session ended before it was described, or the read
	// that describes it failed.
	State          string
	TransactionAge time.Duration
	// ApplicationName is the session's application_name, and QueryAge how
	// long ago its current or last query started; both are empty under the
	// same conditions as State, and ApplicationName also when the client
	// set none.
	ApplicationName string
	QueryAge        time.Duration

	// describeErr is the failed read of the holder's session, named in the
	// message so the operator knows why State is empty.
	describeErr error
}

// Code returns the lingering holder's stable code. The step ended without
// requesting the lock its lock budget bounds, and nothing was executed, so it
// reports the lock budget's code, as a lock that was not granted in time
// does.
func (e *LingeringHolderError) Code() Code {
	return CodeBudgetLockExceeded
}

// Error implements the error interface.
func (e *LingeringHolderError) Error() string {
	backend := fmt.Sprintf("backend %d", e.PID)
	if described := e.describedSession(); len(described) > 0 {
		backend += " (" + strings.Join(described, ", ") + ")"
	}
	// Each claim is about the reads that completed: the last one can be cut
	// off by the deadline, so nothing is known about the table after it.
	held := fmt.Sprintf("%s held a lock on %s at every read of the %s the step waited, the last read included",
		backend, e.Table, waitDuration(e.Watched))
	if e.Overlapped {
		held = fmt.Sprintf("transactions that overlapped without a break held a lock on %s at every read of the %s the step waited, and %s held it at the last read",
			e.Table, waitDuration(e.Watched), backend)
	}
	msg := held + ", so the step did not request its lock and no reader or writer queued behind it"
	if e.describeErr != nil {
		msg += fmt.Sprintf(" (its session could not be described: %v)", e.describeErr)
	}
	return msg
}

// waitDuration prints a wait to the second, or to the millisecond when it
// is shorter than a second, so a short wait does not print as 0s.
func waitDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// describedSession is what pg_stat_activity showed of the holder's
// session, in the order an operator reads it: what it is doing, how long
// its transaction has been open, which client it is, and when its query
// started. A session the role cannot see shows nothing.
func (e *LingeringHolderError) describedSession() []string {
	if e.State == "" {
		return nil
	}
	described := []string{e.State}
	if e.TransactionAge > 0 {
		described = append(described, "transaction open for "+e.TransactionAge.Round(time.Second).String())
	}
	if e.ApplicationName != "" {
		described = append(described, fmt.Sprintf("application %q", e.ApplicationName))
	}
	if e.QueryAge > 0 {
		described = append(described, "query started "+e.QueryAge.Round(time.Second).String()+" ago")
	}
	return described
}

// AwaitAccessExclusive is the wait outside the lock queue for a caller about
// to request ACCESS EXCLUSIVE on tables, each named in schema and locked
// with its partitions and inheritance children, as LOCK TABLE without ONLY
// locks them. It returns nil once no reader or writer has held a lock on
// any of them across two reads of pg_locks lockHolderSampleGap apart, and
// a *LingeringHolderError naming the holder when one still held its lock
// once limit ran out, in which case the caller must not request the lock:
// it would queue behind the holder, and every later reader and writer of
// the table behind itself. A wait that ends on its own error, such as ctx
// ending or a read of pg_locks failing, returns a *LockWaitError wrapping
// it, and the lock was not requested either. now and sleep are the wait's
// clock. report, when set, receives the lingering holder while the wait
// lasts and nil when it ends.
func AwaitAccessExclusive(ctx context.Context, pool *pgxpool.Pool, schema string, tables []string, limit time.Duration,
	now func() time.Time, sleep func(context.Context, time.Duration) error, report func(*progress.LockHolderWait)) error {
	locked := make([]lockedTable, 0, len(tables))
	for _, table := range tables {
		locked = append(locked, lockedTable{schema: schema, table: table, descendants: true, modes: readAndWriteLockModes()})
	}
	if report == nil {
		report = func(*progress.LockHolderWait) {}
	}
	return awaitLockQueue(ctx, pool, locked, limit, holderWaitClock{now: now, sleep: sleep}, report)
}

// awaitLockQueue waits outside the lock queue (waitOutsideLockQueue) and
// returns a *LingeringHolderError when the wait ran out with a holder still
// holding its lock, and a *LockWaitError when the wait itself returned an
// error, such as the caller's context ending: either way the lock was never
// requested. A wait that ran out on its catalog reads, with no holder
// seen, returns nil: nothing is known to be in the way, so the step requests
// its lock under its lock budget.
func awaitLockQueue(ctx context.Context, pool *pgxpool.Pool, tables []lockedTable, limit time.Duration, clock holderWaitClock, report func(*progress.LockHolderWait)) error {
	outcome, err := waitOutsideLockQueue(ctx, pool, tables, limit, clock, report)
	if err != nil {
		if ctx.Err() != nil {
			// The caller ended the wait, as a caller ends an accepted
			// blocking path's lock request: its own cancellation, with
			// nothing submitted.
			err = fmt.Errorf("%w: the step was still waiting outside the lock queue, so nothing was submitted: %w", ErrCancelledByCaller, err)
		}
		return &LockWaitError{Err: err}
	}
	if !outcome.exhausted || outcome.holder.pid == 0 {
		return nil
	}
	// A wait runs out only when every read that completed shared a holder
	// with the read before it, so the table was held at each of them, though
	// the holder named may have been there for only the last few. A holder
	// first seen after the first read is the end of such a chain.
	lingering := &LingeringHolderError{
		PID:        uint32(outcome.holder.pid),
		Table:      outcome.holder.table,
		Watched:    outcome.waited,
		Overlapped: outcome.holder.since > 0,
	}
	describeHolder(ctx, pool, lingering)
	return lingering
}

// describeHolder fills in the holder's state, transaction age, application
// name, and query age from pg_stat_activity, so an operator can tell a
// session left idle in a transaction from a long report, and which client
// it is. The wait itself reads only pg_locks, which needs no privilege;
// pg_stat_activity shows another role's session only to a role allowed to
// see it, so for any other role they stay empty. A session that ended since
// the wait's last read has nothing to describe. The query text is left out:
// it can carry row values.
//
// The description is best effort: a read that fails leaves them empty
// and its error is named in the message, so the step still ends with the
// typed error that names the holder and carries the lock budget's code, not
// a generic failure.
func describeHolder(ctx context.Context, pool *pgxpool.Pool, lingering *LingeringHolderError) {
	var state, application *string
	var age, queryAge *time.Duration
	err := pool.QueryRow(ctx, `
		SELECT a.state, pg_catalog.now() OPERATOR(pg_catalog.-) a.xact_start,
			a.application_name, pg_catalog.now() OPERATOR(pg_catalog.-) a.query_start
		FROM pg_catalog.pg_stat_activity a
		WHERE a.pid OPERATOR(pg_catalog.=) $1`, int32(lingering.PID)).Scan(&state, &age, &application, &queryAge)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		lingering.describeErr = err
		return
	}
	if state != nil {
		lingering.State = *state
	}
	if age != nil {
		lingering.TransactionAge = *age
	}
	if application != nil {
		lingering.ApplicationName = *application
	}
	if queryAge != nil {
		lingering.QueryAge = *queryAge
	}
}

// oldestHolder returns the holder first seen earliest.
func oldestHolder(holders map[string]lockHolder) lockHolder {
	var oldest lockHolder
	first := true
	for _, holder := range holders {
		if first || holder.since < oldest.since {
			oldest, first = holder, false
		}
	}
	return oldest
}

// lockedRelation is one relation a step locks for a lockedTable: the table
// itself (root) or a partition or inheritance child below it.
type lockedRelation struct {
	oid  uint32
	root bool
}

// on returns t as it applies to rel: with partitionModes as its modes on a
// relation below the table.
func (t lockedTable) on(rel lockedRelation) lockedTable {
	if rel.root || t.partitionModes == nil {
		return t
	}
	t.modes = t.partitionModes
	return t
}

// lockedRelations resolves the relations a step locks for one table: the
// table, resolved the way the attempt's statement resolves its name
// (schema-qualified when the proof carries a schema, on the session
// search_path otherwise), and, when descendants is set, every partition and
// inheritance child below it. A name that resolves to nothing returns no
// relations.
func lockedRelations(ctx context.Context, pool *pgxpool.Pool, schema, table string, descendants bool) ([]lockedRelation, error) {
	rows, err := pool.Query(ctx, `
		WITH RECURSIVE target(relid) AS (
			SELECT pg_catalog.to_regclass(CASE
				WHEN $1::pg_catalog.text OPERATOR(pg_catalog.=) '' THEN pg_catalog.quote_ident($2::pg_catalog.text)
				ELSE pg_catalog.quote_ident($1::pg_catalog.text) OPERATOR(pg_catalog.||) '.'
					OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2::pg_catalog.text)
			END)::pg_catalog.oid
		), tree(relid) AS (
			SELECT relid FROM target WHERE relid IS NOT NULL
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
			WHERE $3::pg_catalog.bool
		)
		SELECT tree.relid, tree.relid OPERATOR(pg_catalog.=) target.relid
		FROM tree CROSS JOIN target`, schema, table, descendants)
	if err != nil {
		return nil, fmt.Errorf("resolve %s for its lock holders: %w", qualifiedName(schema, table), err)
	}
	defer rows.Close()
	var relations []lockedRelation
	for rows.Next() {
		var relation lockedRelation
		if err := rows.Scan(&relation.oid, &relation.root); err != nil {
			return nil, fmt.Errorf("resolve %s for its lock holders: %w", qualifiedName(schema, table), err)
		}
		relations = append(relations, relation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve %s for its lock holders: %w", qualifiedName(schema, table), err)
	}
	return relations, nil
}

// conflictingLockHoldersSQL reads the granted locks in this database on
// the relations $1 names in the modes $2 names, held by any backend but
// this one. It runs on the caller's pool, so every catalog name, operator,
// and type is qualified and a lookalike on the session's search_path
// cannot hide a holder (CO-9).
// INV: CO-9
const conflictingLockHoldersSQL = `
	SELECT l.virtualtransaction, l.pid, l.relation, l.mode
	FROM pg_catalog.pg_locks l
	WHERE l.locktype OPERATOR(pg_catalog.=) 'relation'
	  AND l.database OPERATOR(pg_catalog.=) (
		SELECT d.oid FROM pg_catalog.pg_database d
		WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
	  AND l.relation OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])
	  AND l.mode OPERATOR(pg_catalog.=) ANY ($2::pg_catalog.text[])
	  AND l.granted
	  AND l.pid IS NOT NULL
	  AND l.pid OPERATOR(pg_catalog.<>) pg_catalog.pg_backend_pid()`

// conflictingLockHolders returns, by virtual transaction ID, the sessions
// other than this one holding a granted lock on one of the relations in a
// mode that conflicts there, each with its backend's PID and the table it was
// resolved from.
func conflictingLockHolders(ctx context.Context, pool *pgxpool.Pool, relations map[uint32]lockedTable) (map[string]lockHolder, error) {
	oids := make([]uint32, 0, len(relations))
	for oid := range relations {
		oids = append(oids, oid)
	}
	rows, err := pool.Query(ctx, conflictingLockHoldersSQL, oids, readAndWriteLockModes())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	holders := make(map[string]lockHolder)
	for rows.Next() {
		var vxid, mode string
		var pid int32
		var relation uint32
		if err := rows.Scan(&vxid, &pid, &relation, &mode); err != nil {
			return nil, err
		}
		t := relations[relation]
		if !slices.Contains(t.modes, mode) {
			continue
		}
		holders[vxid] = lockHolder{pid: pid, table: qualifiedName(t.schema, t.table)}
	}
	return holders, rows.Err()
}

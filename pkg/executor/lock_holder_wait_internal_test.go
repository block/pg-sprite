// White-box tests of the wait a step takes outside the lock queue: which
// holders it waits on, that it reads the real catalog on a session whose
// search_path lists a decoy schema ahead of pg_catalog, that one deadline
// bounds the whole wait, and what it reports while it waits.

package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// holderWaitFixture is a server, an admin pool on it, and a throwaway schema.
type holderWaitFixture struct {
	url    string
	admin  *pgxpool.Pool
	schema string
}

func newHolderWaitFixture(t *testing.T) holderWaitFixture {
	t.Helper()
	url := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	return holderWaitFixture{url: url, admin: admin, schema: testutil.NewSchema(t, admin)}
}

func (f holderWaitFixture) exec(t *testing.T, sql string) {
	t.Helper()
	_, err := f.admin.Exec(t.Context(), fmt.Sprintf(sql, f.schema))
	require.NoError(t, err)
}

func parseStatement(t *testing.T, sql string) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne(sql)
	require.NoError(t, err)
	return st
}

// holdLock begins a transaction on pool that runs sql, keeps it open until
// the test ends, and returns its backend PID.
func holdLock(t *testing.T, pool *pgxpool.Pool, sql string) int32 {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tx.Rollback(context.WithoutCancel(t.Context()))
	})
	_, err = tx.Exec(t.Context(), sql)
	require.NoError(t, err)
	var pid int32
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
	return pid
}

// waitFor runs the wait for sql, formatted with the fixture's schema, on table.
func (f holderWaitFixture) waitFor(t *testing.T, pool *pgxpool.Pool, sql, table string, limit time.Duration, clock holderWaitClock) holderWaitOutcome {
	t.Helper()
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf(sql, f.schema)), f.schema, table)
	require.NoError(t, err)
	outcome, err := waitOutsideLockQueue(t.Context(), pool, tables, limit, clock, func(*progress.LockHolderWait) {})
	require.NoError(t, err)
	return outcome
}

// requireOutlasted asserts the wait ran out with pid still holding its lock.
func requireOutlasted(t *testing.T, outcome holderWaitOutcome, pid int32) {
	t.Helper()
	require.True(t, outcome.exhausted, "the holder outlasts the wait")
	assert.Equal(t, pid, outcome.holder.pid)
}

// Decoy = operators on every type the holder queries compare, planted ahead
// of pg_catalog, answer false for every pair. Resolved through search_path,
// the table would resolve to nothing and no holder would match, so the wait
// would return at once. With every operator pg_catalog-qualified it reads the
// real catalog and waits out the reader.
func TestWaitOutsideLockQueueComparesWithTheCatalogOperators(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	for _, typ := range []string{"text", "name", "oid", "integer"} {
		f.exec(t, `
			CREATE FUNCTION %[1]s.never(`+typ+`, `+typ+`) RETURNS boolean
				LANGUAGE sql IMMUTABLE AS 'SELECT false';
			CREATE OPERATOR %[1]s.= (LEFTARG = `+typ+`, RIGHTARG = `+typ+`, FUNCTION = %[1]s.never);
			CREATE OPERATOR %[1]s.<> (LEFTARG = `+typ+`, RIGHTARG = `+typ+`, FUNCTION = %[1]s.never)`)
	}
	f.exec(t, `
		CREATE FUNCTION %[1]s.never_concat(text, text) RETURNS text
			LANGUAGE sql IMMUTABLE AS 'SELECT ''decoy''';
		CREATE OPERATOR %[1]s.|| (LEFTARG = text, RIGHTARG = text, FUNCTION = %[1]s.never_concat)`)
	shadowed := testutil.NewCatalogShadowingPool(t, f.url, f.schema)

	var oidEqual, textEqual bool
	require.NoError(t, shadowed.QueryRow(t.Context(),
		`SELECT 1::oid = 1::oid, 'a'::text = 'a'::text`).Scan(&oidEqual, &textEqual))
	require.False(t, oidEqual, "the decoy oid operator must answer a bare = on this pool")
	require.False(t, textEqual, "the decoy text operator must answer a bare = on this pool")

	readerPID := holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	requireOutlasted(t, f.waitFor(t, shadowed, "ALTER TABLE %s.t ADD COLUMN note text", "t", time.Second, systemHolderWaitClock()), readerPID)
}

// A reader of one partition holds only that partition, not its parent. An
// ALTER TABLE of the parent locks every partition, so it would queue behind
// the reader and waits for it; the same ALTER naming the parent with ONLY
// locks the parent alone and does not wait.
func TestWaitOutsideLockQueueWaitsOnAReaderOfAPartition(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.p (id int NOT NULL) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.p_low PARTITION OF %[1]s.p FOR VALUES FROM (0) TO (100)`)
	readerPID := holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.p_low", f.schema))

	requireOutlasted(t, f.waitFor(t, f.admin, "ALTER TABLE %s.p ADD COLUMN note text", "p", time.Second, systemHolderWaitClock()), readerPID)
	outcome := f.waitFor(t, f.admin, "ALTER TABLE ONLY %s.p ALTER COLUMN id SET DEFAULT 0", "p", time.Second, systemHolderWaitClock())
	assert.False(t, outcome.exhausted, "ONLY locks the parent alone")
}

// Only application reads and writes are waited out. A transaction holding
// SHARE UPDATE EXCLUSIVE, as VACUUM and autovacuum do, is not: waiting would
// not outlast it, and autovacuum gives way to the lock request by itself.
// Adding a foreign key locks the referenced table against writes only, so a
// writer there is waited out and a reader is not.
func TestWaitOutsideLockQueueWaitsOnlyOnReadsAndWrites(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.t (id int PRIMARY KEY);
		CREATE TABLE %[1]s.users (id int PRIMARY KEY);
		CREATE TABLE %[1]s.orders (id int PRIMARY KEY, user_id int)`)
	addFK := "ALTER TABLE %s.orders ADD CONSTRAINT orders_user_fk FOREIGN KEY (user_id) REFERENCES users (id) NOT VALID"

	holdLock(t, f.admin, fmt.Sprintf("LOCK TABLE %s.t IN SHARE UPDATE EXCLUSIVE MODE", f.schema))
	assert.False(t, f.waitFor(t, f.admin, "ALTER TABLE %s.t ADD COLUMN note text", "t", time.Second, systemHolderWaitClock()).exhausted,
		"a maintenance lock is not waited on")

	holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.users", f.schema))
	assert.False(t, f.waitFor(t, f.admin, addFK, "orders", time.Second, systemHolderWaitClock()).exhausted,
		"a reader of the referenced table does not conflict with SHARE ROW EXCLUSIVE")

	writerPID := holdLock(t, f.admin, fmt.Sprintf("INSERT INTO %s.users VALUES (1)", f.schema))
	outcome := f.waitFor(t, f.admin, addFK, "orders", time.Second, systemHolderWaitClock())
	requireOutlasted(t, outcome, writerPID)
	assert.Equal(t, qualifiedName(f.schema, "users"), outcome.holder.table)
}

// Dropping a foreign key takes ACCESS EXCLUSIVE on the table it references,
// which the statement does not name. The step reads that table from the
// catalog, even in another schema, and waits there for a reader as well as a
// writer, so it never queues behind one on a table it only reaches through
// the key. The catalog read is made on a session whose search_path plants
// decoy operators ahead of pg_catalog.
func TestWaitOutsideLockQueueWaitsOnTheTableADroppedForeignKeyReferences(t *testing.T) {
	f := newHolderWaitFixture(t)
	other := testutil.NewSchema(t, f.admin)
	f.exec(t, `
		CREATE TABLE `+other+`.users (id int PRIMARY KEY);
		CREATE TABLE %[1]s.orders (id int PRIMARY KEY, user_id int
			CONSTRAINT orders_user_fk REFERENCES `+other+`.users (id))`)
	for _, typ := range []string{"text", "name", "oid", "char"} {
		f.exec(t, `
			CREATE FUNCTION %[1]s.never(`+typ+`, `+typ+`) RETURNS boolean
				LANGUAGE sql IMMUTABLE AS 'SELECT false';
			CREATE OPERATOR %[1]s.= (LEFTARG = `+typ+`, RIGHTARG = `+typ+`, FUNCTION = %[1]s.never)`)
	}
	shadowed := testutil.NewCatalogShadowingPool(t, f.url, f.schema)
	drop := parseStatement(t, fmt.Sprintf("ALTER TABLE %s.orders DROP CONSTRAINT orders_user_fk", f.schema))
	tables, err := nativeLockedTables(drop, f.schema, "orders")
	require.NoError(t, err)
	tables, err = withDroppedForeignKeyTables(t.Context(), shadowed, drop, f.schema, "orders", tables)
	require.NoError(t, err)
	require.Len(t, tables, 2)
	assert.Equal(t, lockedTable{schema: other, table: "users", descendants: true, modes: readAndWriteLockModes()}, tables[1])

	readerPID := holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.users", other))
	outcome, err := waitOutsideLockQueue(t.Context(), f.admin, tables, time.Second, systemHolderWaitClock(), func(*progress.LockHolderWait) {})
	require.NoError(t, err)
	requireOutlasted(t, outcome, readerPID)
	assert.Equal(t, qualifiedName(other, "users"), outcome.holder.table)

	unrelated := parseStatement(t, fmt.Sprintf("ALTER TABLE %s.orders DROP CONSTRAINT orders_pkey", f.schema))
	kept, err := withDroppedForeignKeyTables(t.Context(), f.admin, unrelated, f.schema, "orders", nil)
	require.NoError(t, err)
	assert.Empty(t, kept, "dropping a key that is not a foreign key reaches no other table")
}

// fakeHolderWaitClock advances only when the wait sleeps, and records each
// sleep.
type fakeHolderWaitClock struct {
	at     time.Time
	sleeps []time.Duration
}

func (c *fakeHolderWaitClock) clock() holderWaitClock {
	return holderWaitClock{
		now: func() time.Time { return c.at },
		sleep: func(_ context.Context, d time.Duration) error {
			c.sleeps = append(c.sleeps, d)
			c.at = c.at.Add(d)
			return nil
		},
	}
}

// A holder that never leaves ends the wait at its limit. The last sleep is
// cut short, keeping back time for one more read, and that read still sees
// the holder, so the wait ends. While the holder lingers, each sample reports
// it with the time waited, and the report clears when the wait ends.
func TestWaitOutsideLockQueueStopsAtItsDeadline(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	readerPID := holdLock(t, f.admin, fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	tables, err := nativeLockedTables(parseStatement(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN note text", f.schema)), f.schema, "t")
	require.NoError(t, err)

	const limit = 500 * time.Millisecond
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	var reports []*progress.LockHolderWait
	outcome, err := waitOutsideLockQueue(t.Context(), f.admin, tables, limit, fake.clock(), func(w *progress.LockHolderWait) {
		reports = append(reports, w)
	})
	require.NoError(t, err)
	requireOutlasted(t, outcome, readerPID)
	lastSleep := limit - 2*lockHolderSampleGap - lockHolderReadReserve
	assert.Equal(t, limit-lockHolderReadReserve, outcome.waited)
	assert.Equal(t, []time.Duration{lockHolderSampleGap, lockHolderSampleGap, lastSleep}, fake.sleeps)
	table := qualifiedName(f.schema, "t")
	assert.Equal(t, []*progress.LockHolderWait{
		{PID: uint32(readerPID), Table: table, Waited: lockHolderSampleGap, Limit: limit},
		{PID: uint32(readerPID), Table: table, Waited: 2 * lockHolderSampleGap, Limit: limit},
		{PID: uint32(readerPID), Table: table, Waited: limit - lockHolderReadReserve, Limit: limit},
		nil,
	}, reports)
}

// A holder that commits during the wait's last, shortened sleep is seen gone
// by the read that follows it, so the wait ends with nothing in the way
// rather than reporting a holder that already finished.
func TestWaitOutsideLockQueueReadsAfterItsLastSleep(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")
	tx, err := f.admin.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.t", f.schema))
	require.NoError(t, err)

	const limit = 500 * time.Millisecond
	fake := &fakeHolderWaitClock{at: time.Unix(0, 0)}
	clock := fake.clock()
	sleep := clock.sleep
	clock.sleep = func(ctx context.Context, d time.Duration) error {
		if d < lockHolderSampleGap {
			require.NoError(t, tx.Rollback(ctx), "the holder finishes during the last sleep")
		}
		return sleep(ctx, d)
	}
	outcome := f.waitFor(t, f.admin, "ALTER TABLE %s.t ADD COLUMN note text", "t", limit, clock)
	assert.False(t, outcome.exhausted, "the read after the last sleep sees the holder gone")
	assert.Equal(t, limit-lockHolderReadReserve, outcome.waited)
}

// A holder whose session cannot be described still ends the step with the
// typed error and the lock budget's code, and the message says why its state
// is missing.
func TestDescribeHolderFailureKeepsTheTypedError(t *testing.T) {
	f := newHolderWaitFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lingering := &LingeringHolderError{PID: 4242, Table: "billing.invoices", Watched: 30 * time.Second}
	describeHolder(ctx, f.admin, lingering)
	assert.Empty(t, lingering.State)
	assert.Zero(t, lingering.TransactionAge)
	assert.Equal(t, CodeBudgetLockExceeded, OutcomeCode(lingering))
	assert.Equal(t, "backend 4242 held a lock on billing.invoices at every read of the 30s the step waited, the last read included, "+
		"so the step did not request its lock and no reader or writer queued behind it "+
		"(its session could not be described: context canceled)", lingering.Error())
}

// The wait's deadline also bounds its catalog reads: a read that starts with
// none of the wait left is cut off by the deadline, and the wait ends as run
// out rather than running a read past its limit.
func TestWaitOutsideLockQueueBoundsItsCatalogReads(t *testing.T) {
	f := newHolderWaitFixture(t)
	f.exec(t, "CREATE TABLE %s.t (id int PRIMARY KEY)")

	const limit = 300 * time.Millisecond
	start := time.Unix(0, 0)
	reads := 0
	clock := holderWaitClock{
		// The first reading starts the wait; every later one finds the
		// whole limit already spent.
		now: func() time.Time {
			reads++
			if reads == 1 {
				return start
			}
			return start.Add(limit)
		},
		sleep: func(context.Context, time.Duration) error {
			require.FailNow(t, "the wait must not sleep once its deadline has passed")
			return nil
		},
	}
	outcome := f.waitFor(t, f.admin, "ALTER TABLE %s.t ADD COLUMN note text", "t", limit, clock)
	assert.True(t, outcome.exhausted)
	assert.Equal(t, limit, outcome.waited)
}

// The statement decides which tables the step locks, which holders conflict
// on each, and whether partitions and children count.
func TestNativeLockedTables(t *testing.T) {
	readWrite, write := readAndWriteLockModes(), writeLockModes()
	tests := []struct {
		sql  string
		want []lockedTable
	}{
		{sql: "ALTER TABLE t ADD COLUMN c int", want: []lockedTable{{"s", "t", true, readWrite, nil}}},
		{sql: "ALTER TABLE ONLY t ALTER COLUMN c SET DEFAULT 0", want: []lockedTable{{"s", "t", false, readWrite, nil}}},
		{sql: "ALTER TABLE t VALIDATE CONSTRAINT c"},
		{sql: "ALTER TABLE t VALIDATE CONSTRAINT c, ADD COLUMN d int", want: []lockedTable{{"s", "t", true, readWrite, nil}}},
		{
			sql:  "ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (u) REFERENCES app.users (id) NOT VALID",
			want: []lockedTable{{"s", "t", true, write, nil}, {"app", "users", true, write, nil}},
		},
		{
			sql:  "ALTER TABLE t ADD COLUMN u int REFERENCES users (id)",
			want: []lockedTable{{"s", "t", true, readWrite, nil}, {"s", "users", true, write, nil}},
		},
		{
			sql:  "ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (p) REFERENCES t (id) NOT VALID",
			want: []lockedTable{{"s", "t", true, write, nil}},
		},
		{sql: "DROP TABLE t", want: []lockedTable{{"s", "t", true, readWrite, nil}}},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			tables, err := nativeLockedTables(parseStatement(t, tt.sql), "s", "t")
			require.NoError(t, err)
			assert.Equal(t, tt.want, tables)
		})
	}
}

// A lingering holder is named with what the role could see of it: its state,
// transaction age, application name, and query age when pg_stat_activity
// shows the session, and only its backend when it does not.
func TestLingeringHolderErrorNamesWhatTheRoleCouldSee(t *testing.T) {
	seen := &LingeringHolderError{PID: 4242, Table: "billing.invoices", Watched: 30 * time.Second, State: "active", TransactionAge: 2*time.Hour + 400*time.Millisecond}
	assert.Equal(t, "backend 4242 (active, transaction open for 2h0m0s) held a lock on billing.invoices at every read of the 30s the step waited, the last read included, "+
		"so the step did not request its lock and no reader or writer queued behind it", seen.Error())

	client := &LingeringHolderError{PID: 4242, Table: "billing.invoices", Watched: 30 * time.Second, State: "idle in transaction",
		TransactionAge: 2 * time.Hour, ApplicationName: "nightly-report", QueryAge: 90 * time.Minute}
	assert.Equal(t, `backend 4242 (idle in transaction, transaction open for 2h0m0s, application "nightly-report", query started 1h30m0s ago) `+
		"held a lock on billing.invoices at every read of the 30s the step waited, the last read included, "+
		"so the step did not request its lock and no reader or writer queued behind it", client.Error(),
		"the client and its last query's start are named, never the query text")

	hidden := &LingeringHolderError{PID: 4242, Table: "billing.invoices", Watched: 30 * time.Second}
	assert.Equal(t, "backend 4242 held a lock on billing.invoices at every read of the 30s the step waited, the last read included, "+
		"so the step did not request its lock and no reader or writer queued behind it", hidden.Error())

	// A holder first seen after the wait's first read ends a chain of
	// overlapping transactions, so the message claims the chain held the
	// table and that backend only at the last read. A wait shorter than a
	// second is printed to the millisecond.
	chain := &LingeringHolderError{PID: 4242, Table: "billing.invoices", Watched: 950 * time.Millisecond, Overlapped: true}
	assert.Equal(t, "transactions that overlapped without a break held a lock on billing.invoices at every read of the 950ms the step waited, "+
		"and backend 4242 held it at the last read, "+
		"so the step did not request its lock and no reader or writer queued behind it", chain.Error())
}

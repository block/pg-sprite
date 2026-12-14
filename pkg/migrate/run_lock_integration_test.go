package migrate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// schemaLockKey is an application's own schema lock: it holds the bigint
// exclusively to change its schema and shared for work a schema change must
// not meet, and hands it to pg-sprite as the run lock.
const schemaLockKey int64 = 0x62757a7a64656c31

// runLockDeadline bounds a run that must stop once its run lock is lost:
// two keepalive intervals and the cancellation of the statement in flight,
// with margin.
const runLockDeadline = 30 * time.Second

// runLockFixture is a fresh database, so no other test's advisory locks
// share its key space, with a pool on it and a table to change.
type runLockFixture struct {
	url    string
	pool   *pgxpool.Pool
	schema string
}

func newRunLockFixture(t *testing.T) runLockFixture {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	testutil.ExecInSchema(t, pool, schema, `CREATE TABLE orders (
		id bigint PRIMARY KEY,
		note text
	)`)
	return runLockFixture{url: url, pool: pool, schema: schema}
}

// options is runOptions holding the application's key as the run lock.
func (f runLockFixture) options(wait, keepalive time.Duration) migrate.Options {
	opts := runOptions()
	opts.Connection = dbconn.Config{URL: f.url}
	opts.RunLock = &migrate.RunLock{Key: schemaLockKey, Wait: wait, Keepalive: keepalive}
	return opts
}

// holdKey takes the application's key on a session of its own named
// applicationName, with lockFunction, pg_advisory_lock or
// pg_advisory_lock_shared, and returns the session's backend PID.
func (f runLockFixture) holdKey(t *testing.T, applicationName, lockFunction string) uint32 {
	t.Helper()
	cfg, err := pgx.ParseConfig(f.url)
	require.NoError(t, err)
	cfg.RuntimeParams["application_name"] = applicationName
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	_, err = conn.Exec(t.Context(), "SELECT "+lockFunction+"($1::bigint)", schemaLockKey)
	require.NoError(t, err)
	return conn.PgConn().PID()
}

// columnExists reports whether orders has the named column.
func (f runLockFixture) columnExists(t *testing.T, column string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 'orders' AND column_name = $2)`, f.schema, column).Scan(&exists))
	return exists
}

// keyHolders lists the backends granted the application's key in the
// fixture's database.
func (f runLockFixture) keyHolders(t *testing.T) []uint32 {
	t.Helper()
	key := schemaLockKey
	return testutil.AdvisoryLockHolders(t, f.pool, int32(uint32(uint64(key)>>32)), int32(uint32(key)))
}

// A desired-state run handed the application's key while the application
// holds it exclusively, as it does to change the schema itself, is refused
// once the wait runs out, naming the holder, and plans and runs nothing.
func TestRunDesiredRefusedWhileTheRunLockIsHeldExclusively(t *testing.T) {
	f := newRunLockFixture(t)
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	desired := parseDesired(t, `CREATE TABLE orders (
		id bigint PRIMARY KEY,
		note text,
		region text
	)`)
	res, err := migrate.RunDesired(t.Context(), f.pool, migrate.DesiredRequest{Schema: f.schema, Desired: desired},
		f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, res.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, res.Class)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		res.RunLockHolders)
	assert.Empty(t, res.Plan.Statements, "nothing was planned")
	assert.False(t, f.columnExists(t, "region"), "nothing was executed")
}

// An imperative run handed the key while the application holds it shared,
// as each step of its own destructive work does, is refused the same way:
// a shared holder excludes the run as an exclusive one does.
func TestRunRefusedWhileTheRunLockIsHeldShared(t *testing.T) {
	f := newRunLockFixture(t)
	holder := f.holdKey(t, "relay-deletion", "pg_advisory_lock_shared")

	st := parseOne(t, fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN region text", f.schema))
	v, err := migrate.Run(t.Context(), f.pool, st, f.options(0, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, v.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-deletion", Mode: verdict.RunLockModeShared}},
		v.RunLockHolders)
	assert.False(t, f.columnExists(t, "region"), "nothing was executed")
}

// A run with the key free takes it, converges the table while holding it,
// and lets it go as it returns, so the application can take it again.
func TestRunDesiredHoldsTheRunLockAndReleasesIt(t *testing.T) {
	f := newRunLockFixture(t)
	desired := parseDesired(t, `CREATE TABLE orders (
		id bigint PRIMARY KEY,
		note text,
		region text
	);
	CREATE INDEX orders_region_idx ON orders (region);`)
	res, err := migrate.RunDesired(t.Context(), f.pool, migrate.DesiredRequest{Schema: f.schema, Desired: desired},
		f.options(0, 0))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Equal(t, &migrate.Convergence{Status: migrate.ConvergenceVerified}, res.Convergence)
	assert.True(t, f.columnExists(t, "region"))
	assert.Empty(t, f.keyHolders(t), "the run lock is released when the run returns")
}

// A run whose run lock session dies while an index build runs stops with
// the lost-lock error rather than finishing the build unprotected: the
// session's keepalive notices the loss and cancels the build in flight.
// The build is held on a snapshot another session keeps open, so the loss
// lands while it runs.
func TestRunDesiredStopsWhenTheRunLockIsLost(t *testing.T) {
	f := newRunLockFixture(t)
	snapshot, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, snapshot.Rollback(context.WithoutCancel(t.Context()))) })
	var one int
	require.NoError(t, snapshot.QueryRow(t.Context(), "SELECT 1").Scan(&one), "take the snapshot the build waits out")

	desired := parseDesired(t, `CREATE TABLE orders (
		id bigint PRIMARY KEY,
		note text
	);
	CREATE INDEX orders_note_idx ON orders (note);`)
	type outcome struct {
		res migrate.DesiredResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := migrate.RunDesired(t.Context(), f.pool, migrate.DesiredRequest{Schema: f.schema, Desired: desired},
			f.options(0, 100*time.Millisecond))
		done <- outcome{res, err}
	}()
	require.Eventually(t, func() bool {
		blocked, err := testutil.BlockedBy(t.Context(), f.pool, snapshot.Conn().PgConn().PID())
		return err == nil && blocked
	}, runLockDeadline, 20*time.Millisecond, "the index build must be waiting out the held snapshot")

	holders := f.keyHolders(t)
	require.Len(t, holders, 1, "the run holds its run lock while the build runs")
	var terminated bool
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT pg_terminate_backend($1)", holders[0]).Scan(&terminated))
	require.True(t, terminated)

	select {
	case got := <-done:
		require.ErrorIs(t, got.err, dbconn.ErrRunLockLost)
		require.ErrorIs(t, got.err, dbconn.ErrInvariantViolation)
		assert.Equal(t, verdict.OutcomeFailed, got.res.Outcome)
	case <-time.After(runLockDeadline):
		t.Fatalf("the run did not stop within %s of losing its run lock", runLockDeadline)
	}
	var valid bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM pg_index WHERE indexrelid = to_regclass($1) AND indisvalid)`,
		f.schema+".orders_note_idx").Scan(&valid))
	assert.False(t, valid, "the build was stopped, not finished")
}

// createOrderStatus creates the fixture's live enum type, which the enum
// type tests add a label to.
func (f runLockFixture) createOrderStatus(t *testing.T) {
	t.Helper()
	testutil.ExecInSchema(t, f.pool, f.schema, `CREATE TYPE order_status AS ENUM ('new', 'shipped')`)
}

// A desired enum type file handed the application's key while the
// application holds it exclusively is refused the way a table file is:
// once the wait runs out, naming the holder, with nothing planned and the
// type's labels as they were.
func TestRunDesiredEnumTypeRefusedWhileTheRunLockIsHeld(t *testing.T) {
	f := newRunLockFixture(t)
	f.createOrderStatus(t)
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	desired := parseEnumType(t, `CREATE TYPE order_status AS ENUM ('new', 'shipped', 'delivered');`)
	res, err := migrate.RunDesiredEnumType(t.Context(), f.pool, migrate.EnumTypeRequest{Schema: f.schema, Desired: desired},
		f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, res.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		res.RunLockHolders)
	assert.Empty(t, res.Plan.Statements, "nothing was planned")
	assert.Equal(t, []string{"new", "shipped"}, liveEnumLabels(t, f.pool, f.schema, "order_status"), "nothing was executed")
}

// A desired enum type file with the key free takes it, adds the label
// while holding it, and lets it go as it returns.
func TestRunDesiredEnumTypeHoldsTheRunLockAndReleasesIt(t *testing.T) {
	f := newRunLockFixture(t)
	f.createOrderStatus(t)

	desired := parseEnumType(t, `CREATE TYPE order_status AS ENUM ('new', 'shipped', 'delivered');`)
	res, err := migrate.RunDesiredEnumType(t.Context(), f.pool, migrate.EnumTypeRequest{Schema: f.schema, Desired: desired},
		f.options(0, 0))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Equal(t, []string{"new", "shipped", "delivered"}, liveEnumLabels(t, f.pool, f.schema, "order_status"))
	assert.Empty(t, f.keyHolders(t), "the run lock is released when the run returns")
}

// A desired sequence file handed the application's key while the
// application holds it is refused once the wait runs out, naming the
// holder, and creates nothing:
//
//	CREATE SEQUENCE invoice_number START WITH 1000;
func TestRunDesiredSequenceRefusedWhileTheRunLockIsHeld(t *testing.T) {
	f := newRunLockFixture(t)
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	desired := parseSequence(t, `CREATE SEQUENCE invoice_number START WITH 1000;`)
	res, err := migrate.RunDesiredSequence(t.Context(), f.pool, migrate.SequenceRequest{Schema: f.schema, Desired: desired},
		f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, res.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		res.RunLockHolders)
	assert.False(t, f.relationExists(t, "invoice_number"), "nothing was executed")
}

// A desired extension file handed the key while the application holds it is
// refused the same way, and installs nothing:
//
//	CREATE EXTENSION pgcrypto;
func TestRunDesiredExtensionRefusedWhileTheRunLockIsHeld(t *testing.T) {
	f := newRunLockFixture(t)
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	desired := parseExtension(t, `CREATE EXTENSION pgcrypto;`)
	res, err := migrate.RunDesiredExtension(t.Context(), f.pool, migrate.ExtensionRequest{Schema: f.schema, Desired: desired},
		f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, res.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		res.RunLockHolders)
	var installed bool
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_extension WHERE extname = 'pgcrypto')`).Scan(&installed))
	assert.False(t, installed, "nothing was executed")
}

// A desired partitions file handed the key while the application holds it
// is refused the same way, and creates no partition of the live parent:
//
//	CREATE TABLE events (
//	    id bigint NOT NULL,
//	    day date NOT NULL
//	) PARTITION BY RANGE (day);
func TestRunDesiredPartitionsRefusedWhileTheRunLockIsHeld(t *testing.T) {
	f := newRunLockFixture(t)
	testutil.ExecInSchema(t, f.pool, f.schema, `CREATE TABLE events (
		id bigint NOT NULL,
		day date NOT NULL
	) PARTITION BY RANGE (day)`)
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	desired := parsePartitions(t, `CREATE TABLE events_2027 PARTITION OF events
    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');`)
	res, err := migrate.RunDesiredPartitions(t.Context(), f.pool, migrate.PartitionsRequest{Schema: f.schema, Desired: desired},
		f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, res.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		res.RunLockHolders)
	assert.False(t, f.relationExists(t, "events_2027"), "nothing was executed")
}

// A reviewed drop of orders handed the key while the application holds it
// is refused before it reads the table, naming the holder, and orders stays.
func TestRunDropTableRefusedWhileTheRunLockIsHeld(t *testing.T) {
	f := newRunLockFixture(t)
	req := migrate.DropTableRequest{Schema: f.schema, Table: "orders", AllowDestructive: f.schema + ".orders"}
	preview, err := migrate.PreviewDropTable(t.Context(), f.pool, req)
	require.NoError(t, err)
	req.ExpectedFingerprint = preview.Fingerprint
	holder := f.holdKey(t, "relay-migrator", "pg_advisory_lock")

	v, err := migrate.RunDropTable(t.Context(), f.pool, req, f.options(200*time.Millisecond, 0))
	require.NoError(t, err, "a refusal returns no error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonRunLockHeld, v.Reason)
	assert.Equal(t, []verdict.RunLockHolder{{PID: holder, ApplicationName: "relay-migrator", Mode: verdict.RunLockModeExclusive}},
		v.RunLockHolders)
	assert.True(t, f.relationExists(t, "orders"), "nothing was dropped")
}

// relationExists reports whether the fixture's schema holds a relation of
// that name.
func (f runLockFixture) relationExists(t *testing.T, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`,
		pgx.Identifier{f.schema, name}.Sanitize()).Scan(&exists))
	return exists
}

// A run whose Options.Connection reaches another database than its pool
// takes the key there, where it excludes nothing the run changes. The
// pool's confirmation sees no holder, and the run fails as the wiring
// mistake it is, an invariant violation that is not a lost run lock, with
// nothing executed.
func TestRunFailsWhenTheRunLockSessionReachesAnotherDatabase(t *testing.T) {
	f := newRunLockFixture(t)
	opts := f.options(0, 0)
	opts.Connection = dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))}

	st := parseOne(t, fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN region text", f.schema))
	_, err := migrate.Run(t.Context(), f.pool, st, opts)
	require.ErrorIs(t, err, dbconn.ErrInvariantViolation)
	assert.NotErrorIs(t, err, dbconn.ErrRunLockLost, "a lock taken in the wrong database was never the run's to lose")
	assert.False(t, f.columnExists(t, "region"), "nothing was executed")
}

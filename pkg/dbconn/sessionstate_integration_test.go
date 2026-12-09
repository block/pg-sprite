package dbconn_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// The engine's execution bounds are session settings: the pool sends
// lock_timeout and statement_timeout on every connection and every
// statement then relies on them. On a connection that keeps its session,
// they are there.
func TestPoolCarriesItsSessionTimeouts(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{
		URL:              testutil.StartPostgres(t),
		LockTimeout:      1500 * time.Millisecond,
		StatementTimeout: 7 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	assert.Equal(t, "1500ms", sessionSetting(t, pool, "lock_timeout"))
	assert.Equal(t, "7s", sessionSetting(t, pool, "statement_timeout"))
}

// A database's own settings for how values print and read back stay out of
// pg-sprite's sessions: the pool pins them on every connection, so the text
// it reads from the catalog is the same on every database, and the
// replication session pins the same ones, so the pool reads the stream's
// values the way the stream printed them.
func TestPoolPinsTheOutputFormatOverTheDatabaseSettings(t *testing.T) {
	dbURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	setup, err := pgxpool.New(t.Context(), dbURL)
	require.NoError(t, err)
	defer setup.Close()
	var database string
	require.NoError(t, setup.QueryRow(t.Context(), "SELECT current_database()").Scan(&database))
	for _, setting := range []string{"datestyle = 'SQL, DMY'", "intervalstyle = 'sql_standard'", "extra_float_digits = 0", "standard_conforming_strings = off", "client_encoding = 'LATIN1'", "timezone = 'Asia/Tokyo'"} {
		_, err = setup.Exec(t.Context(), fmt.Sprintf("ALTER DATABASE %s SET %s", pgx.Identifier{database}.Sanitize(), setting))
		require.NoError(t, err)
	}

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	assert.Equal(t, "ISO, MDY", sessionSetting(t, pool, "DateStyle"))
	assert.Equal(t, "postgres", sessionSetting(t, pool, "IntervalStyle"))
	assert.Equal(t, "3", sessionSetting(t, pool, "extra_float_digits"))
	assert.Equal(t, "on", sessionSetting(t, pool, "standard_conforming_strings"))
	assert.Equal(t, "UTF8", sessionSetting(t, pool, "client_encoding"))
	assert.Equal(t, "Asia/Tokyo", sessionSetting(t, pool, "TimeZone"), "the zone stays the database's own")

	replication, err := dbconn.ConnectReplication(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, replication.Close(context.WithoutCancel(t.Context()))) })
	show := func(name string) string {
		results, err := replication.Exec(t.Context(), "SHOW "+name).ReadAll()
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Len(t, results[0].Rows, 1)
		return string(results[0].Rows[0][0])
	}
	assert.Equal(t, "ISO, MDY", show("DateStyle"), "the stream prints values the way the pool reads them")
	assert.Equal(t, "postgres", show("IntervalStyle"))
	assert.Equal(t, "3", show("extra_float_digits"))
	assert.Equal(t, "on", show("standard_conforming_strings"))
	assert.Equal(t, "UTF8", show("client_encoding"))
	assert.Equal(t, "Asia/Tokyo", show("TimeZone"))

	session, err := dbconn.ConnectSession(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, session.Close(context.WithoutCancel(t.Context()))) })
	var dateStyle, encoding string
	require.NoError(t, session.QueryRow(t.Context(), "SELECT pg_catalog.current_setting('DateStyle'), pg_catalog.current_setting('client_encoding')").Scan(&dateStyle, &encoding))
	assert.Equal(t, "ISO, MDY", dateStyle, "a dedicated session prints values the way the pool does")
	assert.Equal(t, "UTF8", encoding)
}

// A SQL_ASCII database stores bytes without declaring their encoding, and
// its server converts nothing, so a UTF-8 session would only refuse the
// rows whose bytes are not valid UTF-8. The pool and the replication session
// pin SQL_ASCII there instead, and carry such a row's bytes as stored, the
// way the stream must print it and the catch-up must write it back.
func TestSessionsOnASQLASCIIDatabaseTakeItsBytesAsStored(t *testing.T) {
	dbURL := testutil.NewDatabaseWithEncoding(t, testutil.StartPostgres(t), "SQL_ASCII")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	assert.Equal(t, "SQL_ASCII", sessionSetting(t, pool, "client_encoding"))
	assert.Equal(t, "ISO, MDY", sessionSetting(t, pool, "DateStyle"), "the rest of the output format is pinned as on any database")
	var stored string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_catalog.convert_from('\x636166e9'::bytea, 'SQL_ASCII')`).Scan(&stored))
	assert.Equal(t, "caf\xe9", stored, "a byte that is not valid UTF-8 arrives as stored")

	replication, err := dbconn.ConnectReplication(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, replication.Close(context.WithoutCancel(t.Context()))) })
	results, err := replication.Exec(t.Context(), "SHOW client_encoding").ReadAll()
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Rows, 1)
	assert.Equal(t, "SQL_ASCII", string(results[0].Rows[0][0]), "the stream prints such a row as stored")
}

// pgx runs a simple-protocol query that has arguments only with
// client_encoding UTF8, and a session on a SQL_ASCII database pins
// SQL_ASCII, so a pool asked for the simple protocol there is refused when
// it opens, naming the mode to use instead, rather than failing every
// parameterized statement later. The exec mode opens and runs one.
func TestNewPoolRefusesTheSimpleProtocolOnASQLASCIIDatabase(t *testing.T) {
	dbURL := testutil.NewDatabaseWithEncoding(t, testutil.StartPostgres(t), "SQL_ASCII")

	_, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL, QueryExecMode: pgx.QueryExecModeSimpleProtocol})
	require.ErrorIs(t, err, dbconn.ErrSimpleProtocolOnSQLASCII)
	assert.Contains(t, err.Error(), "QueryExecModeExec", "the refusal names the mode to use")

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL, QueryExecMode: pgx.QueryExecModeExec})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var echoed string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT $1::text", "plain").Scan(&echoed))
	assert.Equal(t, "plain", echoed)
}

// A session-mode PgBouncer keeps one server session per client, but it
// refuses a startup parameter it neither tracks nor ignores, and the pool
// sends its session bounds and output format that way. The pool sets each of
// them again by statement once connected, so it retries the login without
// what the pooler refused rather than refuse to connect: an operator does not
// have to edit the pooler's ignore_startup_parameters before pg-sprite can
// reach the database, and the session still holds every setting.
func TestNewPoolConnectsThroughASessionPoolerThatRefusesItsStartupParameters(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncerWith(t, testutil.SessionPooling,
		map[string]string{"IGNORE_STARTUP_PARAMETERS": ""})

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pooledURL, LockTimeout: 4 * time.Second})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	assert.Equal(t, "4s", sessionSetting(t, pool, "lock_timeout"), "the bound is set by statement when the pooler refuses it at login")
	assert.Equal(t, "3", sessionSetting(t, pool, "extra_float_digits"), "the output format is pinned by statement too")

	// A dedicated session sends the same startup parameters, so it retries
	// the same way.
	conn, err := dbconn.ConnectSession(t.Context(), dbconn.Config{URL: pooledURL, LockTimeout: 4 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	var shown string
	require.NoError(t, conn.QueryRow(t.Context(), "SHOW lock_timeout").Scan(&shown))
	assert.Equal(t, "4s", shown)

	// A replication session sends them too. It never runs the pool's
	// preparation, so the bounds it dropped at login are set on it by
	// statement instead.
	replication, err := dbconn.ConnectReplication(t.Context(), dbconn.Config{URL: pooledURL, LockTimeout: 4 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, replication.Close(context.WithoutCancel(t.Context()))) })
	for setting, want := range map[string]string{"lock_timeout": "4s", "extra_float_digits": "3"} {
		results, err := replication.Exec(t.Context(), "SHOW "+setting).ReadAll()
		require.NoError(t, err, setting)
		require.Len(t, results, 1, setting)
		require.Len(t, results[0].Rows, 1, setting)
		assert.Equal(t, want, string(results[0].Rows[0][0]), setting)
	}
}

// A transaction-mode PgBouncer that refuses the startup parameters is still
// refused once the login is retried without them: the retry only reaches the
// affinity proof, which a pooler with no stable session fails. The operator
// reads the remedy that applies to them, a session endpoint, rather than a
// list of parameters to ignore that would only lead to the same refusal.
func TestNewPoolRefusesATransactionPoolerThatRefusesItsStartupParameters(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncerWith(t, testutil.TransactionPooling,
		map[string]string{"IGNORE_STARTUP_PARAMETERS": ""})

	_, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pooledURL})

	require.Error(t, err)
	assert.NotErrorIs(t, err, dbconn.ErrStartupParameterRefused)
	assert.True(t, errors.Is(err, dbconn.ErrNoSessionAffinity) || errors.Is(err, dbconn.ErrSessionSettingsDiscarded),
		"a transaction-mode pooler is refused for its pool mode: %v", err)
	assert.Contains(t, err.Error(), "session-mode endpoint")
}

// A transaction-mode pooler gives a client no stable server session, so a
// bound set on one statement's backend may simply not be there for the next
// one. The engine would run unbounded while believing it was bounded: an
// ALTER that queues would sit at the head of the lock queue indefinitely,
// blocking every reader and writer behind it. That is LK-2 gone, silently,
// so the pool refuses to open at all.
//
// Reading the bounds back cannot catch this on its own — an idle pooler
// hands the same backend out again and reports them present — so the
// refusal rests on the affinity proof, which forces the rebind.
func TestNewPoolRefusesAConnectionThatDiscardsSessionTimeouts(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncer(t, testutil.TransactionPooling)

	_, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pooledURL})

	require.ErrorIs(t, err, dbconn.ErrNoSessionAffinity)
	assert.Contains(t, err.Error(), "session-mode endpoint",
		"the refusal must name what to change")
}

// A statement-mode pooler returns the backend to its pool after every
// statement and refuses any transaction that spans more than one, so the
// engine has neither a session for its bounds and locks nor a transaction for
// a chunk copy, a guarded write, or the cutover. The affinity proof's own
// transaction is the first thing to hit the refusal, and the pool reports it
// as the typed no-session-affinity refusal, naming what to change, so a
// caller routes it like the transaction-mode case above.
func TestNewPoolRefusesStatementPooling(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncer(t, testutil.StatementPooling)

	_, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pooledURL})

	require.ErrorIs(t, err, dbconn.ErrNoSessionAffinity)
	assert.Contains(t, err.Error(), "session-mode endpoint",
		"the refusal must name what to change")
	// The pooler's own refusal stays in the chain, so the detail names it.
	// PgBouncer reports it as protocol_violation and closes the connection.
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "08P01", pgErr.Code)
	assert.Equal(t, "FATAL", pgErr.Severity)
}

// A session-mode pooler with no backend to spare makes a client wait, and
// PgBouncer ends the wait with the same FATAL protocol_violation it uses to
// refuse a transaction block in statement mode. The pool here has two
// backends: another client holds one, the connection under proof takes the
// other, and the proof's second connection waits for a third until
// query_wait_timeout fires. The pinner is a plain pool, so nothing has run
// on its connection before the proof does. That is a supported endpoint
// short of capacity, not one without session affinity, so the proof fails
// with the pooler's error and not with the typed refusal that would tell the
// operator to change the endpoint.
func TestProveSessionAffinityDoesNotReadAnExhaustedSessionPoolAsNoAffinity(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncerWith(t, testutil.SessionPooling, map[string]string{
		"DEFAULT_POOL_SIZE":  "2",
		"QUERY_WAIT_TIMEOUT": "2",
	})
	// Session mode keeps the backend a client's first statement got until
	// the client disconnects, so each of these holds one of the two.
	connectAndPinBackend(t, pooledURL)
	conn := connectAndPinBackend(t, pooledURL)
	pinnerCfg, err := pgxpool.ParseConfig(pooledURL)
	require.NoError(t, err)
	pinnerCfg.MaxConns = 1
	pinner, err := pgxpool.NewWithConfig(t.Context(), pinnerCfg)
	require.NoError(t, err)
	t.Cleanup(pinner.Close)

	err = dbconn.ProveSessionAffinity(t.Context(), conn, pinner, 0)

	require.Error(t, err)
	assert.NotErrorIs(t, err, dbconn.ErrNoSessionAffinity)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the pooler's own error stays in the chain")
	assert.Equal(t, "08P01", pgErr.Code)
}

// connectAndPinBackend opens a client connection to url and runs one
// statement on it, so a session-mode pooler binds it a backend.
func connectAndPinBackend(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	_, err = conn.Exec(t.Context(), "SELECT 1")
	require.NoError(t, err)
	return conn
}

// The refusal is keyed on whether the session keeps the settings, not on
// whether a pooler is present. Session pooling gives a client connection its
// own backend for the connection's lifetime, which carries the startup
// parameters, so a pooled connection string is not refused for being pooled
// — this is what lets pg-sprite run against a hosted platform whose
// session-mode endpoint is the same host on a different port.
func TestNewPoolAcceptsSessionPooling(t *testing.T) {
	pooledURL := testutil.StartPostgresBehindPgBouncer(t, testutil.SessionPooling)

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pooledURL, LockTimeout: 2 * time.Second})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	assert.Equal(t, "2s", sessionSetting(t, pool, "lock_timeout"))
}

// A timeout below one millisecond is refused before any connection is made,
// by both ways of opening a session (LK-2). PostgreSQL counts these settings
// in whole milliseconds and reads 0 as no timeout, so such a request would
// reach the server as no bound at all, and a read-back comparing 0 with 0
// could not tell. One millisecond, the smallest bound the server can hold,
// opens a session that carries it.
func TestSubMillisecondTimeoutNeverYieldsAnUnboundedSession(t *testing.T) {
	url := testutil.StartPostgres(t)

	_, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, LockTimeout: 500 * time.Microsecond})
	require.ErrorIs(t, err, dbconn.ErrInvalidTimeout)

	conn, err := dbconn.ConnectSession(t.Context(), dbconn.Config{URL: url, StatementTimeout: 500 * time.Microsecond})
	require.ErrorIs(t, err, dbconn.ErrInvalidTimeout)
	assert.Nil(t, conn)

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, LockTimeout: time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	assert.Equal(t, "1ms", sessionSetting(t, pool, "lock_timeout"))
}

// sessionSetting reads a timeout the server actually holds, as SHOW renders
// it — the value the engine's bounds really have, not the one it asked for.
// SHOW reads it without a catalog lookup, so the read cannot wait on a
// catalog lock under a bound as small as 1ms.
func sessionSetting(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var shown string
	require.NoError(t, pool.QueryRow(t.Context(), "SHOW "+name).Scan(&shown))
	return shown
}

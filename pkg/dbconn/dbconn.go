// Package dbconn is the engine's database connectivity layer: pgx pool
// construction with safe session defaults (lock_timeout, statement_timeout),
// RDS/Aurora TLS, bounded retries for transient errors, and a helper to
// terminate backends blocking a session's lock acquisition.
package dbconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/tracelog"
)

// Defaults for the session timeouts every pooled connection runs under. Every
// statement the engine issues is bounded: lock_timeout keeps the engine from
// sitting at the head of the lock queue (the lock-queue pile-up), and
// statement_timeout bounds runaway work.
const (
	DefaultLockTimeout      = 3 * time.Second
	DefaultStatementTimeout = 30 * time.Second
	// DefaultConnectTimeout bounds each dial attempt.
	DefaultConnectTimeout = 10 * time.Second
)

// Config describes a connection target. Zero values keep sensible defaults
// (ours for the session timeouts, pgxpool's for pool sizing and lifecycle) —
// decisions, not options.
type Config struct {
	// URL is a libpq connection string or URL (postgres://...).
	URL string
	// Database, when set, names the database every connection opens in place
	// of the one URL names, with every other setting of URL kept as given.
	// Empty keeps URL's database.
	Database string
	// LockTimeout is applied as the session lock_timeout on every connection.
	// Zero means DefaultLockTimeout; any other value must be at least one
	// millisecond and at most 2147483647ms, or the connection is refused with
	// ErrInvalidTimeout.
	LockTimeout time.Duration
	// StatementTimeout is applied as the session statement_timeout on every
	// connection. Zero means DefaultStatementTimeout; any other value must be
	// at least one millisecond and at most 2147483647ms, or the connection is
	// refused with ErrInvalidTimeout.
	StatementTimeout time.Duration
	// ConnectTimeout bounds each dial attempt. The session affinity proof
	// runs against the same server and opens a connection of its own, so its
	// budget is this plus the proof's own floor. Zero means
	// DefaultConnectTimeout.
	ConnectTimeout time.Duration
	// CACertPath, when set, enables verify-full TLS using the given CA bundle
	// (e.g. the RDS/Aurora global bundle) and overrides whatever sslmode the
	// URL asks for: every connection attempt, including each host of a
	// multi-host URL, is verified against the bundle, and none falls back to
	// an unencrypted or unverified session. The bundle always means
	// verify-full: sslmode=verify-ca is promoted to verify the host name as
	// well. Each attempt keeps the client certificate (sslcert / sslkey) and
	// ALPN (sslnegotiation=direct) the URL configures, and a unix-domain
	// socket host stays without TLS, which PostgreSQL does not offer over a
	// socket. A URL that selects sslmode=disable alongside it is refused with
	// ErrCACertWithSSLModeDisable. Unset, RDS/Aurora endpoints in
	// the partitions the embedded bundle covers are auto-verified with it
	// (see rds.go), each host of a multi-host URL against its own name; an
	// RDS/Aurora endpoint in any other partition (GovCloud) refuses to open
	// with ErrRDSBundleDoesNotCoverHost unless its connection string selects
	// an sslmode that needs no roots, and a URL with no sslmode that lists an
	// RDS/Aurora endpoint beside another host refuses with
	// ErrMixedRDSAndOtherHosts.
	//
	// pgx reads the sslcert / sslkey files again for every TLS handshake, so
	// they must stay readable for as long as the pool opens connections; a
	// rotated certificate is picked up by the next connection.
	CACertPath string

	// RequirePQTLS, when set, refuses every connection whose TLS handshake
	// does not negotiate a hybrid post-quantum key exchange
	// (X25519MLKEM768), so a recorded session cannot be decrypted later by a
	// quantum computer. Each network attempt offers only post-quantum groups
	// over TLS 1.3, and checks the group the server chose. A connection
	// string cannot name a group, so it offers X25519MLKEM768 alone; a
	// BeforeConnect hook that sets CurvePreferences can offer another
	// post-quantum group, and any classical group it names is dropped. A
	// server that cannot negotiate one, such as PostgreSQL before 18, one
	// without the group in ssl_groups, or one whose TLS library does not
	// implement it, refuses the handshake with a handshake_failure alert,
	// and a process whose GODEBUG disables the group (tlsmlkem=0) has
	// nothing to offer; both fail with ErrNoPQTLS, as a server that
	// negotiates a classical group anyway does, on the pool's connections,
	// ConnectSession, and ConnectReplication alike. The error still wraps
	// the server's alert or the client's TLS error. Any other handshake
	// failure, such as a certificate that does not verify, is not
	// ErrNoPQTLS, and one such as a connection dropped mid-handshake stays
	// Retryable, as it is without the requirement; ErrNoPQTLS is not
	// Retryable. Behind a connection pooler or proxy the handshake's peer
	// is the pooler, so the requirement covers the hop to it and says
	// nothing of the hop from it to PostgreSQL.
	//
	// A connection string with an attempt that would connect without TLS,
	// or without verifying the server certificate, is refused before
	// dialing with ErrPQTLSNeedsVerifiedTLS. A unix-domain socket stays
	// without TLS. What a BeforeConnect hook leaves is held again, so a hook
	// that replaces the TLS config cannot turn the requirement off.
	//
	// The requirement covers the connections dialed from this Config only.
	// A schema change run dials from migrate.Options.Connection and
	// migrate.Options.CopySwap.Connection as well as from the pool's
	// Config, so a caller sets it on all three: a session dialed from one
	// without it connects over whatever TLS that Config allows.
	RequirePQTLS bool

	// ApplicationName is the application_name every session reports, and so
	// what pg_stat_activity, and a TableLockHeldError naming the session
	// holding a table lock, show for it. A caller sets it to say which
	// process, and which run of it, a session belongs to, so a refusal read
	// from another process names the run in the way. Empty means
	// "pg-sprite". PostgreSQL keeps the first 63 bytes and replaces any
	// character outside printable ASCII with a question mark. A name holding
	// a NUL byte is refused before any connection is opened: the startup
	// packet carries each parameter as a NUL-terminated string, so the
	// server would never see the name to replace it.
	ApplicationName string

	// Pool sizing and lifecycle. Zero values keep pgxpool's defaults.
	//
	// NOTE: the advisory-lock connection (LK-1) must NOT come from this pool:
	// session-scoped locks die with their session, and lifetime/idle
	// recycling would silently release the lock. The lock helper owns a bare
	// dedicated connection exempt from pool recycling.
	MaxConns int32
	// MaxConnsFloor raises the pool's default size to at least this many
	// connections, for a caller that knows how many sessions its work holds
	// at once. It applies only to the default: when MaxConns is zero and the
	// URL carries no pool_max_conns. A size the caller or the URL sets is
	// kept as given, even below the floor, so the work that needs more
	// connections refuses the pool rather than overriding the operator.
	MaxConnsFloor         int32
	MinConns              int32
	MaxConnLifetime       time.Duration
	MaxConnLifetimeJitter time.Duration
	MaxConnIdleTime       time.Duration
	HealthCheckPeriod     time.Duration

	// QueryExecMode overrides pgx's default protocol usage — e.g.
	// pgx.QueryExecModeExec when a transaction-pooling proxy that cannot
	// handle prepared statements sits in front of the pool. Zero keeps pgx's
	// default (statement caching). pgx.QueryExecModeSimpleProtocol is
	// refused on a SQL_ASCII database (ErrSimpleProtocolOnSQLASCII): pgx
	// runs a simple-protocol query that has arguments only with
	// client_encoding UTF8, and such a database's sessions pin SQL_ASCII.
	QueryExecMode pgx.QueryExecMode
	// Logger, when set, enables statement-level tracing (pgx tracelog) at
	// debug level through the given slog logger.
	Logger *slog.Logger
	// BeforeConnect, when set, can mutate each new connection's config just
	// before dialing — the hook for short-lived credentials such as RDS IAM
	// authentication tokens. A hook that changes TLS edits the TLSConfig it
	// is given in place: pgx ties the sslcert / sslkey certificate to that
	// config, so replacing it, even with its own Clone, connects without the
	// certificate.
	BeforeConnect func(context.Context, *pgx.ConnConfig) error
}

// NewPool builds a pgx pool from cfg, applies the session defaults, and
// verifies connectivity with a ping before returning. Each physical
// connection has any pg_catalog entry that another schema precedes removed
// from its search_path (see unshadowCatalog), so a schema listed ahead of
// an explicit pg_catalog no longer shadows the catalog while every other
// entry stays as configured.
//
// It proves session affinity before returning, which needs a second
// connection to the same server for the length of the proof. The server —
// or the pooler in front of it — must have one connection to spare beyond
// this pool's own, or NewPool fails rather than opening a pool whose bounds
// were never proven to hold.
func NewPool(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	pc, err := buildPoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	pool, err := openPinnedPool(ctx, pc)
	if err != nil {
		return nil, err
	}
	if err := verifySessionSettings(ctx, pool, sessionBounds(resolveTimeouts(cfg))); err != nil {
		pool.Close()
		return nil, err
	}
	// Reading the bounds back is not enough on its own. A transaction-mode
	// pooler that happens to hand this pool the same backend twice reports
	// the bounds this pool just set, so the read-back can answer healthily
	// on a connection whose next statement lands on a backend that never
	// saw them. The proof forces the rebind instead of waiting for load to
	// produce it.
	if err := proveSessionAffinity(ctx, pool, pc); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// openPinnedPool opens a pool from pc and pings it. A pooler that refuses a
// startup parameter the pool also sets by statement is retried without it
// (dropRefusedLoginSetting), and the bounds and output format still reach
// the session through AfterConnect, which verifySessionSettings then reads
// back. Any other refusal is returned typed as ErrStartupParameterRefused.
func openPinnedPool(ctx context.Context, pc *pgxpool.Config) (*pgxpool.Pool, error) {
	for {
		pool, err := pgxpool.NewWithConfig(ctx, pc)
		if err != nil {
			return nil, fmt.Errorf("create pool: %w", err)
		}
		err = pool.Ping(ctx)
		if err == nil {
			return pool, nil
		}
		pool.Close()
		if _, ok := dropRefusedLoginSetting(err, pc.ConnConfig.RuntimeParams); ok {
			continue
		}
		if refusal := startupParameterRefusal(err, pc.ConnConfig.RuntimeParams); refusal != nil {
			return nil, refusal
		}
		return nil, fmt.Errorf("ping after connect: %w", err)
	}
}

// proveSessionAffinity runs the affinity proof on one of the pool's own
// connections.
func proveSessionAffinity(ctx context.Context, pool *pgxpool.Pool, pc *pgxpool.Config) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire a connection to prove session affinity: %w", err)
	}
	defer conn.Release()
	return proveAffinityOn(ctx, conn, pc)
}

// proveAffinityOn runs the affinity proof on conn, a connection opened from
// pc. The second connection the proof needs comes from a throwaway pool of
// its own rather than from the caller's: the proof would otherwise need two
// of the caller's connections, which a pool sized at one — or a bare
// dedicated connection — does not have, and a check that quietly skips
// itself is not a check. The throwaway pool lives only for the proof. A
// refusal carries the remedy an operator acts on.
func proveAffinityOn(ctx context.Context, conn AdvisoryLockHolder, pc *pgxpool.Config) error {
	pinnerCfg := pc.Copy()
	pinnerCfg.MaxConns = 1
	pinnerCfg.MinConns = 0
	pinnerCfg.ConnConfig.RuntimeParams["application_name"] = "pg-sprite (session probe)"
	pinner, err := pgxpool.NewWithConfig(ctx, pinnerCfg)
	if err != nil {
		return fmt.Errorf("open a second connection to prove session affinity: %w", err)
	}
	defer pinner.Close()

	if err := ProveSessionAffinity(ctx, conn, pinner, affinityProbeBound(pc.ConnConfig.ConnectTimeout)); err != nil {
		if errors.Is(err, ErrNoSessionAffinity) {
			return fmt.Errorf("%w; %s", err, sessionEndpointRemedy)
		}
		return err
	}
	return nil
}

// resolveTimeouts applies the package defaults to an unset timeout. The pool
// sends these as startup parameters and NewPool verifies the session kept
// them, so both paths must resolve them the same way.
func resolveTimeouts(cfg Config) (lock, statement time.Duration) {
	lock, statement = cfg.LockTimeout, cfg.StatementTimeout
	if lock == 0 {
		lock = DefaultLockTimeout
	}
	if statement == 0 {
		statement = DefaultStatementTimeout
	}
	return lock, statement
}

// ServerVersion reads the connected server's server_version setting.
// Plan reports carry it because classification is version-sensitive: a
// stored report names the server whose rules produced it.
//
// INV: CO-9 — the pool may be the caller's own, with a path that lists
// another schema ahead of pg_catalog, so the function is qualified.
func ServerVersion(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var v string
	if err := pool.QueryRow(ctx, "SELECT pg_catalog.current_setting('server_version')").Scan(&v); err != nil {
		return "", fmt.Errorf("read server_version: %w", err)
	}
	return v, nil
}

// ServerMajor reads the connected server's numeric major version.
//
// INV: CO-9 — as ServerVersion; the division is done here rather than in
// SQL, where `/` would resolve through the caller's path.
func ServerMajor(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var num int
	if err := pool.QueryRow(ctx, "SELECT pg_catalog.current_setting('server_version_num')::int").Scan(&num); err != nil {
		return 0, fmt.Errorf("read server major version: %w", err)
	}
	return num / 10000, nil
}

// ServerVersionAndMajor reads the connected server's server_version setting
// and its numeric major version in one round trip, for a caller that needs
// both: the version a report names and the major its rules turn on.
//
// INV: CO-9 — as ServerVersion and ServerMajor.
func ServerVersionAndMajor(ctx context.Context, pool *pgxpool.Pool) (string, int, error) {
	var (
		v   string
		num int
	)
	if err := pool.QueryRow(ctx, "SELECT pg_catalog.current_setting('server_version'), pg_catalog.current_setting('server_version_num')::int").Scan(&v, &num); err != nil {
		return "", 0, fmt.Errorf("read server_version and server_version_num: %w", err)
	}
	return v, num / 10000, nil
}

// IndexBuildProgress is one server observation of a concurrent index build.
type IndexBuildProgress struct {
	Phase            string
	BlocksDone       uint64
	BlocksTotal      uint64
	TuplesDone       uint64
	TuplesTotal      uint64
	LockersTotal     uint64
	LockersDone      uint64
	CurrentLockerPID uint32
}

// RowQuerier is the session capability needed for a progress observation.
type RowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ConcurrentIndexProgress reads the active build owned by backendPID. The
// boolean is false when PostgreSQL has not published the row yet or the build
// has already left the progress view.
func ConcurrentIndexProgress(ctx context.Context, session RowQuerier, backendPID uint32) (IndexBuildProgress, bool, error) {
	var p IndexBuildProgress
	var currentLockerPID *int32
	err := session.QueryRow(ctx, `SELECT phase, blocks_done, blocks_total, tuples_done, tuples_total,
		lockers_total, lockers_done, current_locker_pid
		FROM pg_catalog.pg_stat_progress_create_index WHERE pid = $1`, backendPID).
		Scan(&p.Phase, &p.BlocksDone, &p.BlocksTotal, &p.TuplesDone, &p.TuplesTotal,
			&p.LockersTotal, &p.LockersDone, &currentLockerPID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, fmt.Errorf("read concurrent index progress for backend %d: %w", backendPID, err)
	}
	if currentLockerPID != nil {
		p.CurrentLockerPID = uint32(*currentLockerPID)
	}
	return p, true, nil
}

// defaultApplicationName is the application_name of a session whose Config
// names none.
const defaultApplicationName = "pg-sprite"

// validateApplicationName refuses an ApplicationName that cannot reach the
// server intact. Every other byte is the server's to replace; a NUL would end
// the parameter inside the startup packet.
func validateApplicationName(cfg Config) error {
	if strings.ContainsRune(cfg.ApplicationName, 0) {
		return fmt.Errorf("application name %q contains a NUL byte, which a PostgreSQL startup parameter cannot carry", cfg.ApplicationName)
	}
	return nil
}

// applicationName is the application_name cfg's sessions report.
func applicationName(cfg Config) string {
	if cfg.ApplicationName == "" {
		return defaultApplicationName
	}
	return cfg.ApplicationName
}

// buildPoolConfig translates Config into a pgxpool configuration. It is pure
// (no dialing), so every option's wiring is unit-testable without a server.
func buildPoolConfig(cfg Config) (*pgxpool.Config, error) {
	if err := validateTimeouts(cfg); err != nil {
		return nil, err
	}
	if err := validateApplicationName(cfg); err != nil {
		return nil, err
	}
	pc, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse connection config: %w", err)
	}
	if cfg.Database != "" {
		pc.ConnConfig.Database = cfg.Database
	}

	lockTimeout, stmtTimeout := resolveTimeouts(cfg)
	rp := pc.ConnConfig.RuntimeParams
	// A bare integer is interpreted by PostgreSQL as milliseconds.
	rp["lock_timeout"] = strconv.FormatInt(lockTimeout.Milliseconds(), 10)
	rp["statement_timeout"] = strconv.FormatInt(stmtTimeout.Milliseconds(), 10)
	rp["application_name"] = applicationName(cfg)
	requestOutputFormat(rp)
	// The same two bounds are also applied as statements on every new
	// connection. A startup parameter is the earliest a bound can take
	// effect, but it is the pooler's to forward: PgBouncer drops any
	// parameter in its ignore_startup_parameters list, in session mode as
	// well as transaction mode, so an operator connecting through a
	// session-mode endpoint would otherwise silently run unbounded. A SET
	// is an ordinary statement that no pooler strips, and in session mode
	// it persists for the connection's life. It is also why a login refused
	// over one of these parameters is retried without it (openPinnedPool).
	//
	// The bounds are applied before the search_path repair so that the
	// repair's own statements run under them too. The output format is
	// pinned the same way, by statement, for the same reason.
	pc.AfterConnect = chainAfterConnect(
		applySessionBounds(lockTimeout, stmtTimeout),
		pinOutputFormat,
		unshadowCatalog,
	)

	connectTimeout := cfg.ConnectTimeout
	if connectTimeout == 0 {
		connectTimeout = DefaultConnectTimeout
	}
	pc.ConnConfig.ConnectTimeout = connectTimeout

	if err := configureTLS(pc, cfg); err != nil {
		return nil, err
	}
	if cfg.RequirePQTLS {
		if err := requirePQTLS(&pc.ConnConfig.Config); err != nil {
			return nil, err
		}
	}

	if err := sizePool(pc, cfg); err != nil {
		return nil, err
	}
	if cfg.MinConns > 0 {
		pc.MinConns = cfg.MinConns
	}
	if cfg.MaxConnLifetime > 0 {
		pc.MaxConnLifetime = cfg.MaxConnLifetime
	}
	if cfg.MaxConnLifetimeJitter > 0 {
		pc.MaxConnLifetimeJitter = cfg.MaxConnLifetimeJitter
	}
	if cfg.MaxConnIdleTime > 0 {
		pc.MaxConnIdleTime = cfg.MaxConnIdleTime
	}
	if cfg.HealthCheckPeriod > 0 {
		pc.HealthCheckPeriod = cfg.HealthCheckPeriod
	}
	if cfg.QueryExecMode != 0 {
		pc.ConnConfig.DefaultQueryExecMode = cfg.QueryExecMode
	}
	if cfg.BeforeConnect != nil {
		pc.BeforeConnect = func(ctx context.Context, cc *pgx.ConnConfig) error {
			return runBeforeConnect(ctx, cfg, cc)
		}
	}
	if cfg.Logger != nil {
		pc.ConnConfig.Tracer = &tracelog.TraceLog{
			Logger:   slogTraceLogger{logger: cfg.Logger},
			LogLevel: tracelog.LogLevelDebug,
		}
	}
	return pc, nil
}

// slogTraceLogger adapts slog to pgx's tracelog logger interface.
type slogTraceLogger struct {
	logger *slog.Logger
}

func (l slogTraceLogger) Log(ctx context.Context, level tracelog.LogLevel, msg string, data map[string]any) {
	attrs := make([]any, 0, len(data)*2)
	for k, v := range data {
		attrs = append(attrs, k, v)
	}
	var slogLevel slog.Level
	switch level {
	case tracelog.LogLevelTrace, tracelog.LogLevelDebug:
		slogLevel = slog.LevelDebug
	case tracelog.LogLevelInfo:
		slogLevel = slog.LevelInfo
	case tracelog.LogLevelWarn:
		slogLevel = slog.LevelWarn
	default:
		slogLevel = slog.LevelError
	}
	l.logger.Log(ctx, slogLevel, msg, attrs...)
}

// loadCABundle reads the CA bundle at caCertPath into a cert pool.
func loadCABundle(caCertPath string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("CA bundle %s contains no usable certificates", caCertPath)
	}
	return roots, nil
}

// configureTLS decides the pool's TLS setup: an explicit CA bundle wins;
// otherwise RDS/Aurora endpoints get TLS automatically via the embedded RDS
// global bundle (see rds.go); everything else keeps whatever the connection
// string asked for.
//
// Every host of a multi-host connection string is judged, not just the
// first. An RDS/Aurora endpoint the embedded bundle cannot verify never
// falls through to pgx's default, which is encrypted-but-unauthenticated
// with a plaintext fallback: without an sslmode of its own, or with one that
// asks for verification the bundle cannot supply, it is an error naming the
// host and the remedy, and so is a host beside an RDS/Aurora endpoint that
// is not one when no sslmode is named. An explicit sslmode that needs no
// roots is honored on every attempt alike.
func configureTLS(pc *pgxpool.Config, cfg Config) error {
	cc := &pc.ConnConfig.Config
	switch {
	case cfg.CACertPath != "":
		return pinToCABundle(pc, cfg)
	case !listsRDSHost(cc):
		// No managed endpoint: the connection string's choice stands.
		return nil
	case dsnNamesSSLMode(cfg.URL):
		// The caller chose an sslmode; honor it — but where verification
		// was requested without a root bundle, supply the embedded RDS
		// roots, which are not in system trust stores.
		return supplyRDSRoots(cc)
	default:
		// No explicit sslmode: auto-enable verify-full with the embedded
		// bundle on every host, dropping the plaintext fallbacks the
		// default sslmode would otherwise allow.
		return pinToRDSBundle(cc)
	}
}

// requestsVerificationWithoutRoots reports whether a parsed TLS config asks
// the TLS stack to verify the server certificate (sslmode=verify-full) but
// carries no roots to verify against (no sslrootcert). pgx implements
// verify-ca through its own peer-certificate callback with verification
// nominally skipped, so that mode is left to it.
func requestsVerificationWithoutRoots(tc *tls.Config) bool {
	if tc == nil || tc.InsecureSkipVerify {
		return false
	}
	return tc.RootCAs == nil
}

// uncoveredRDSHostError names the endpoint the embedded bundle cannot verify
// and the two ways to supply roots for its partition.
func uncoveredRDSHostError(host string) error {
	return fmt.Errorf("configure TLS for %s: %w; set CACertPath to that partition's RDS CA bundle, "+
		"or pass sslrootcert with sslmode=verify-full in the connection string",
		host, ErrRDSBundleDoesNotCoverHost)
}

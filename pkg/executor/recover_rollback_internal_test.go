package executor

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// stallingProxy forwards TCP connections to a PostgreSQL server until it is
// stalled, after which it holds every byte in either direction: a network
// that stops delivering without closing the connection, so a client waits
// for a reply that never comes.
type stallingProxy struct {
	addr    string
	mu      sync.Mutex
	stalled bool
	resumed chan struct{}
}

// startStallingProxy listens on a local port and forwards each connection to
// upstream. Its goroutines end when the test ends.
func startStallingProxy(t *testing.T, upstream string) *stallingProxy {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &stallingProxy{addr: l.Addr().String(), resumed: make(chan struct{})}
	var (
		wg      sync.WaitGroup
		connsMu sync.Mutex
		conns   []net.Conn
	)
	t.Cleanup(func() {
		assert.NoError(t, l.Close())
		p.resume()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close() // the copy goroutines own no other way to stop
		}
		connsMu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := new(net.Dialer).DialContext(context.WithoutCancel(t.Context()), "tcp", upstream)
			if err != nil {
				_ = client.Close() // the dial failed; the client sees the close
				continue
			}
			connsMu.Lock()
			conns = append(conns, client, server)
			connsMu.Unlock()
			wg.Go(func() { p.copy(server, client) })
			wg.Go(func() { p.copy(client, server) })
		}
	})
	return p
}

// copy forwards src to dst, holding each chunk while the proxy is stalled.
func (p *stallingProxy) copy(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.wait()
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			// The other side sees the end too, as it would without a
			// proxy in between.
			_ = dst.Close()
			return
		}
	}
}

func (p *stallingProxy) wait() {
	p.mu.Lock()
	stalled, resumed := p.stalled, p.resumed
	p.mu.Unlock()
	if stalled {
		<-resumed
	}
}

func (p *stallingProxy) stall() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stalled = true
}

func (p *stallingProxy) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stalled {
		p.stalled = false
		close(p.resumed)
		p.resumed = make(chan struct{})
	}
}

// stallingPoolConfig returns a pool config for the server at url whose
// connections go through a stalling proxy, and the proxy.
func stallingPoolConfig(t *testing.T, url string) (*pgxpool.Config, *stallingProxy) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	proxy := startStallingProxy(t, net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port))))
	host, port, err := net.SplitHostPort(proxy.addr)
	require.NoError(t, err)
	portNum, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg.ConnConfig.Host, cfg.ConnConfig.Port = host, uint16(portNum)
	return cfg, proxy
}

// stopAfterTracer runs onEnd once, with the connection that ran it, as soon
// as the first statement that starts with after has finished.
type stopAfterTracer struct {
	after string
	onEnd func(*pgx.Conn)
	mu    sync.Mutex
	last  string
	fired bool
}

func (s *stopAfterTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = d.SQL
	return ctx
}

func (s *stopAfterTracer) TraceQueryEnd(_ context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fired && strings.HasPrefix(s.last, s.after) {
		s.fired = true
		s.onEnd(conn)
	}
}

// The abandonment proof holds SHARE UPDATE EXCLUSIVE on the table when the
// caller stops it and the network stops delivering. quarantineAbandonedIndex
// still returns within sessionCleanupTimeout, because its deferred rollback
// is bounded, and closes the connection. The server, which never hears from
// the client, ends the session once it has sat idle in the transaction past
// the proof's idle bound, which releases the lock while the network is still
// down; without that bound the lock stays until the network recovers.
func TestQuarantineStoppedMidProofGivesWayAndTheServerFreesItsLock(t *testing.T) {
	url := testutil.StartPostgres(t)
	direct, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(direct.Close)
	schema := testutil.NewSchema(t, direct)
	_, err = direct.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY,
		    c  int
		);
		INSERT INTO %[1]s.t VALUES (1, 7), (2, 7)`, schema))
	require.NoError(t, err)
	// The duplicate values fail the unique build and leave its invalid
	// index behind, the entry the recovery quarantines.
	buildSQL := fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY idx_left ON %s.t (c)", schema)
	_, err = direct.Exec(t.Context(), buildSQL)
	require.Error(t, err)

	heldBy := func(pid uint32) bool {
		var n int
		require.NoError(t, direct.QueryRow(context.WithoutCancel(t.Context()), `
			SELECT count(*) FROM pg_locks
			 WHERE pid = $1
			   AND mode = 'ShareUpdateExclusiveLock'
			   AND relation = format('%I.t', $2::text)::regclass`, int32(pid), schema).Scan(&n))
		return n > 0
	}

	cfg, proxy := stallingPoolConfig(t, url)
	cfg.MaxConns = 2
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var pid uint32
	heldAtStop := false
	cfg.ConnConfig.Tracer = &stopAfterTracer{after: "LOCK TABLE", onEnd: func(*pgx.Conn) {
		heldAtStop = heldBy(pid)
		proxy.stall()
		stop()
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	pid = conn.Conn().PgConn().PID()

	build, err := admitConcurrentIndexBuild(buildSQL)
	require.NoError(t, err)
	target, err := resolveTarget(t.Context(), conn, build)
	require.NoError(t, err)
	existing, found, err := inspectInvalidIndex(t.Context(), conn, target.schema, build.index)
	require.NoError(t, err)
	require.True(t, found)

	start := time.Now()
	done := make(chan error, 1)
	var quarantine sync.WaitGroup
	quarantine.Go(func() { done <- quarantineAbandonedIndex(ctx, conn, target, build.index, existing) })
	select {
	case err = <-done:
	case <-time.After(sessionCleanupTimeout + 5*time.Second):
		proxy.resume()
		quarantine.Wait()
		require.FailNow(t, "quarantineAbandonedIndex did not return within its bound")
	}
	elapsed := time.Since(start)
	require.True(t, heldAtStop, "the stop landed while the proof held its lock")
	require.Error(t, err, "the stopped proof renamed nothing")
	assert.Less(t, elapsed, sessionCleanupTimeout+time.Second, "the deferred rollback gives way at sessionCleanupTimeout")
	assert.True(t, conn.Conn().IsClosed(), "a connection whose rollback did not finish is closed")

	// The network is still down: only the server's own idle bound can end
	// the session now.
	serverFreesTheLock := sessionCleanupTimeout + 5*time.Second
	assert.Eventually(t, func() bool { return !heldBy(pid) }, serverFreesTheLock, 100*time.Millisecond,
		"the server released the proof's lock while the client could not reach it")
	proxy.resume()
}

// A recovery stopped between two statements of its abandonment proof rolls
// the proof's transaction back on a live session. Here the network stops
// delivering just as the ROLLBACK is sent, so its reply never comes. The
// rollback gives way within sessionCleanupTimeout, and the connection it
// leaves in an unknown transaction state is closed, so the pool destroys
// it on release and the next acquire gets a different backend.
func TestRollbackBoundedGivesWayWhenTheRoundTripStalls(t *testing.T) {
	cfg, proxy := stallingPoolConfig(t, testutil.StartPostgres(t))
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	// pool.Close waits for every acquired connection, so a failed assertion
	// below must still release this one. A second Release is a no-op.
	t.Cleanup(conn.Release)
	stalledPID := conn.Conn().PgConn().PID()
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT 1")
	require.NoError(t, err)

	stopped, stop := context.WithCancel(t.Context())
	stop()
	proxy.stall()
	done := make(chan error, 1)
	start := time.Now()
	var rollback sync.WaitGroup
	rollback.Go(func() { done <- rollbackBounded(stopped, tx) })
	var rollbackErr error
	select {
	case rollbackErr = <-done:
	case <-time.After(sessionCleanupTimeout + 5*time.Second):
		// Closing the socket ends a rollback that never gives way.
		_ = conn.Conn().PgConn().Conn().Close() // the failure below is the one reported
		rollback.Wait()
		conn.Release()
		require.FailNow(t, "the rollback did not give way within its bound")
	}
	elapsed := time.Since(start)
	t.Logf("the rollback returned after %s", elapsed)
	proxy.resume()

	require.Error(t, rollbackErr, "the stalled rollback did not complete")
	assert.ErrorIs(t, rollbackErr, context.DeadlineExceeded, "the cap, not the stop, ended it: the stop never reaches a detached rollback")
	assert.GreaterOrEqual(t, elapsed, sessionCleanupTimeout-100*time.Millisecond)
	assert.Less(t, elapsed, sessionCleanupTimeout+time.Second, "the rollback gives way at sessionCleanupTimeout")
	assert.True(t, conn.Conn().IsClosed(), "a connection in an unknown transaction state is closed")
	conn.Release()

	next, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer next.Release()
	assert.NotEqual(t, stalledPID, next.Conn().PgConn().PID(), "the pool does not hand the closed connection out again")
	assert.Equal(t, byte('I'), next.Conn().PgConn().TxStatus())
}

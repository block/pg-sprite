package executor

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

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

// A recovery stopped between two statements of its abandonment proof rolls
// the proof's transaction back on a live session. Here the network stops
// delivering just as the ROLLBACK is sent, so its reply never comes. The
// rollback gives way within sessionCleanupTimeout, and the connection it
// leaves in an unknown transaction state is closed, so the pool destroys
// it on release and the next acquire gets a different backend.
func TestRollbackBoundedGivesWayWhenTheRoundTripStalls(t *testing.T) {
	url := testutil.StartPostgres(t)
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	proxy := startStallingProxy(t, net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port))))
	host, port, err := net.SplitHostPort(proxy.addr)
	require.NoError(t, err)
	portNum, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg.ConnConfig.Host, cfg.ConnConfig.Port = host, uint16(portNum)
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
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

package testutil

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// StallingProxy forwards TCP connections to a PostgreSQL server until it is
// stalled, after which it holds every byte in either direction: a network
// that stops delivering without closing the connection, so a client waits
// for a reply that never comes. It is real fault injection for a test of a
// bound on a round trip.
type StallingProxy struct {
	addr    string
	mu      sync.Mutex
	stalled bool
	resumed chan struct{}
}

// startStallingProxy listens on a local port and forwards each connection to
// upstream. Its goroutines end when the test ends.
func startStallingProxy(t *testing.T, upstream string) *StallingProxy {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &StallingProxy{addr: l.Addr().String(), resumed: make(chan struct{})}
	var (
		wg      sync.WaitGroup
		connsMu sync.Mutex
		conns   []net.Conn
	)
	t.Cleanup(func() {
		assert.NoError(t, l.Close())
		p.Resume()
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
func (p *StallingProxy) copy(dst, src net.Conn) {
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

func (p *StallingProxy) wait() {
	p.mu.Lock()
	stalled, resumed := p.stalled, p.resumed
	p.mu.Unlock()
	if stalled {
		<-resumed
	}
}

// Stall makes the proxy hold every byte from now on, in either direction,
// until Resume.
func (p *StallingProxy) Stall() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stalled = true
}

// Resume delivers what the proxy held and forwards again.
func (p *StallingProxy) Resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stalled {
		p.stalled = false
		close(p.resumed)
		p.resumed = make(chan struct{})
	}
}

// StallingPoolConfig returns a pool config for the server at url whose
// connections go through a stalling proxy, and the proxy.
func StallingPoolConfig(t *testing.T, url string) (*pgxpool.Config, *StallingProxy) {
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

// StallingPool is a pool of at most maxConns connections to the server at
// url that reaches it through a stalling proxy, and the proxy. The pool
// closes with the test.
func StallingPool(t *testing.T, url string, maxConns int32) (*pgxpool.Pool, *StallingProxy) {
	t.Helper()
	cfg, proxy := StallingPoolConfig(t, url)
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, proxy
}

// StopAfterTracer runs OnEnd once, with the connection that ran it, as soon
// as the first statement that starts with After, leading white space
// aside, has finished.
type StopAfterTracer struct {
	After string
	OnEnd func(*pgx.Conn)
	mu    sync.Mutex
	last  string
	fired bool
}

// TraceQueryStart records the statement about to run.
func (s *StopAfterTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = d.SQL
	return ctx
}

// TraceQueryEnd runs OnEnd when the statement that finished is the first
// to start with After.
func (s *StopAfterTracer) TraceQueryEnd(_ context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fired && strings.HasPrefix(strings.TrimSpace(s.last), s.After) {
		s.fired = true
		s.OnEnd(conn)
	}
}

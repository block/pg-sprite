package executor

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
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

// stallingConn is a connection whose writes, once stalled, block as a
// socket with a full send buffer does: until the write deadline passes, or
// until the test releases them.
type stallingConn struct {
	net.Conn
	stalled  *atomic.Bool
	released <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
	changed  chan struct{}
}

func newStallingConn(c net.Conn, stalled *atomic.Bool, released <-chan struct{}) *stallingConn {
	return &stallingConn{Conn: c, stalled: stalled, released: released, changed: make(chan struct{})}
}

func (c *stallingConn) setDeadline(d time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = d
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *stallingConn) SetDeadline(d time.Time) error {
	c.setDeadline(d)
	return c.Conn.SetDeadline(d)
}

func (c *stallingConn) SetWriteDeadline(d time.Time) error {
	c.setDeadline(d)
	return c.Conn.SetWriteDeadline(d)
}

// waitStalled blocks a stalled write until the deadline passes, which it
// reports, or until the deadline changes or the test releases the write.
func (c *stallingConn) waitStalled(deadline time.Time, changed <-chan struct{}) (expired bool) {
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-timeout:
		return true
	case <-changed:
	case <-c.released:
		c.stalled.Store(false)
	}
	return false
}

func (c *stallingConn) Write(b []byte) (int, error) {
	for c.stalled.Load() {
		c.mu.Lock()
		deadline, changed := c.deadline, c.changed
		c.mu.Unlock()
		if c.waitStalled(deadline, changed) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	return c.Conn.Write(b)
}

// The attach's session closes within sessionCleanupTimeout even when the
// caller has stopped and the socket no longer takes writes: the close's
// Terminate message is cut off at the bound rather than waited on, so a
// stalled connection cannot hold the run open.
func TestCollectAttachNoticesClosesAStalledSessionWithinTheCleanupBound(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(testutil.StartPostgres(t))
	require.NoError(t, err)
	var stalled atomic.Bool
	released := make(chan struct{})
	t.Cleanup(func() { close(released) })
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return newStallingConn(c, &stalled, released), nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := collectAttachNotices(ctx, pool, func(*pgx.Conn) error {
			stalled.Store(true)
			cancel()
			return nil
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.NoError(t, err, "pgx drops the Terminate write's timeout, so a close that times out is not an error")
		// At least the bound: the close outlives the cancelled caller, so
		// a close context taken from that caller would return at once.
		require.GreaterOrEqual(t, time.Since(start), sessionCleanupTimeout)
		require.Less(t, time.Since(start), sessionCleanupTimeout+2*time.Second)
	case <-time.After(sessionCleanupTimeout + 5*time.Second):
		t.Fatalf("the attach's session did not close within %s of a stalled socket", sessionCleanupTimeout)
	}
}

// errInjectedSessionClose is what a failingCloseConn's close returns.
var errInjectedSessionClose = errors.New("injected failure closing the attach's session")

// failingCloseConn is a connection whose first close fails with
// errInjectedSessionClose after closing the socket. pgconn closes the
// socket a second time on its way out; only the first close is the one its
// caller sees.
type failingCloseConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *failingCloseConn) Close() error {
	err := c.Conn.Close()
	if !c.closed.CompareAndSwap(false, true) {
		return err
	}
	return errors.Join(errInjectedSessionClose, err)
}

// failingClosePool is a pool whose connections' closes fail. The wrapper
// goes in through AfterNetConnect, above TLS, so it sees the close the
// session makes whether or not PG_DSN asks for TLS.
func failingClosePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	beforeConnect := func(_ context.Context, cc *pgx.ConnConfig) error {
		cc.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, c net.Conn) (net.Conn, error) {
			return &failingCloseConn{Conn: c}, nil
		}
		return nil
	}
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t), BeforeConnect: beforeConnect})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// A close that fails after the attempt succeeded leaves the attempt's
// outcome standing: the ATTACH committed, so the step returns what the
// session collected and no error. A close that fails after the attempt
// failed is reported with the attempt's error.
func TestAttachSessionCloseFailureKeepsTheAttemptsOutcome(t *testing.T) {
	t.Run("after a successful attempt", func(t *testing.T) {
		pool := failingClosePool(t)
		const notice = `partition constraint for table "orders_2027" is implied by existing constraints`

		notices, err := collectAttachNotices(t.Context(), pool, func(session *pgx.Conn) error {
			_, err := session.Exec(t.Context(), `DO $$ BEGIN RAISE NOTICE '`+notice+`'; END $$`)
			return err
		})
		require.NoError(t, err)
		assert.Equal(t, []string{notice}, notices, "the notice the session received is kept")
	})

	t.Run("after a failed attempt", func(t *testing.T) {
		pool := failingClosePool(t)
		errAttempt := errors.New("attempt failed")

		_, err := collectAttachNotices(t.Context(), pool, func(*pgx.Conn) error { return errAttempt })
		require.ErrorIs(t, err, errAttempt)
		assert.ErrorIs(t, err, errInjectedSessionClose)
	})
}

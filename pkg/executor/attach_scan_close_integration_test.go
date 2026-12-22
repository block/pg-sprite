package executor

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// errInjectedSessionClose is what an attachCloseFault's close returns when
// it is set to fail.
var errInjectedSessionClose = errors.New("injected failure closing the attach's session")

// terminateMessage is the frontend Terminate message a session's close
// writes: the type byte X and a length of four.
var terminateMessage = []byte{'X', 0, 0, 0, 4}

// attachCloseFault injects faults into the close of the connections opened
// after it is armed, at the network layer. With wedge set, the first such
// connection's Terminate write holds until pgx sets a deadline on the
// socket, as a wedged socket would hold it, so the close returns only when
// its context's deadline makes pgx give up. With fail set, the socket's
// close returns errInjectedSessionClose.
type attachCloseFault struct {
	wedge, fail bool

	armed    atomic.Bool
	wedged   atomic.Bool
	released chan struct{}
}

func newAttachCloseFault(t *testing.T, wedge, fail bool) *attachCloseFault {
	f := &attachCloseFault{wedge: wedge, fail: fail, released: make(chan struct{})}
	t.Cleanup(func() { close(f.released) })
	return f
}

func (f *attachCloseFault) beforeConnect(_ context.Context, cc *pgx.ConnConfig) error {
	dialer := &net.Dialer{}
	armed := f.armed.Load()
	cc.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil || !armed {
			return c, err
		}
		return &attachCloseFaultConn{Conn: c, fault: f, deadlineSet: make(chan struct{}, 1)}, nil
	}
	return nil
}

// attachCloseFaultConn is the connection an armed attachCloseFault dialled.
type attachCloseFaultConn struct {
	net.Conn
	fault       *attachCloseFault
	deadlineSet chan struct{}
	closed      atomic.Bool
}

func (c *attachCloseFaultConn) Write(b []byte) (int, error) {
	if !c.fault.wedge || !bytes.Equal(b, terminateMessage) || !c.fault.wedged.CompareAndSwap(false, true) {
		return c.Conn.Write(b)
	}
	select {
	case <-c.deadlineSet:
		return 0, os.ErrDeadlineExceeded
	case <-c.fault.released:
		return 0, net.ErrClosed
	}
}

func (c *attachCloseFaultConn) SetDeadline(t time.Time) error {
	if !t.IsZero() {
		select {
		case c.deadlineSet <- struct{}{}:
		default:
		}
	}
	return c.Conn.SetDeadline(t)
}

func (c *attachCloseFaultConn) Close() error {
	err := c.Conn.Close()
	// pgconn closes the socket a second time on its way out; only the
	// first close is the one its caller sees.
	if !c.fault.fail || !c.closed.CompareAndSwap(false, true) {
		return err
	}
	return errors.Join(errInjectedSessionClose, err)
}

// attachCloseFaultPool is a pool whose new connections pass through fault.
func attachCloseFaultPool(t *testing.T, fault *attachCloseFault) *pgxpool.Pool {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t), BeforeConnect: fault.beforeConnect})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// The close of the ATTACH's session sends the server a Terminate, which a
// wedged socket holds. The close is capped, so the attach's step returns
// once the cap runs out rather than holding the run, and its advisory lock,
// for as long as the socket stays wedged. The attempt succeeded, so the
// step reports no error.
func TestAttachSessionCloseGivesWayOnAWedgedSocket(t *testing.T) {
	// Cleanups run last first: the fault releases a close still wedged
	// before the test waits for it.
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	fault := newAttachCloseFault(t, true, false)
	pool := attachCloseFaultPool(t, fault)
	fault.armed.Store(true)

	const giveWayWithin = 2 * sessionCleanupTimeout
	done := make(chan error, 1)
	started := time.Now()
	wg.Go(func() {
		_, err := collectAttachNotices(t.Context(), pool, func(session *pgx.Conn) error {
			_, err := session.Exec(t.Context(), "SELECT 1")
			return err
		})
		done <- err
	})

	select {
	case err := <-done:
		require.NoError(t, err)
		assert.True(t, fault.wedged.Load(), "the close's Terminate reached the wedged socket")
		assert.GreaterOrEqual(t, time.Since(started), sessionCleanupTimeout, "the close waited out its cap")
	case <-time.After(giveWayWithin):
		t.Fatalf("closing the attach's session did not give way within %s", giveWayWithin)
	}
}

// A close that fails after the attempt succeeded leaves the attempt's
// outcome standing: the ATTACH committed, so the step returns what the
// session collected and no error. A close that fails after the attempt
// failed is reported with the attempt's error.
func TestAttachSessionCloseFailureKeepsTheAttemptsOutcome(t *testing.T) {
	t.Run("after a successful attempt", func(t *testing.T) {
		fault := newAttachCloseFault(t, false, true)
		pool := attachCloseFaultPool(t, fault)
		fault.armed.Store(true)

		const notice = `partition constraint for table "orders_2027" is implied by existing constraints`
		notices, err := collectAttachNotices(t.Context(), pool, func(session *pgx.Conn) error {
			_, err := session.Exec(t.Context(), `DO $$ BEGIN RAISE NOTICE '`+notice+`'; END $$`)
			return err
		})
		require.NoError(t, err)
		assert.Equal(t, impliedNotices{count: 1, first: notice}, notices.table, "the notice the session received is kept")
	})

	t.Run("after a failed attempt", func(t *testing.T) {
		fault := newAttachCloseFault(t, false, true)
		pool := attachCloseFaultPool(t, fault)
		fault.armed.Store(true)
		errAttempt := errors.New("attempt failed")

		_, err := collectAttachNotices(t.Context(), pool, func(*pgx.Conn) error { return errAttempt })
		require.ErrorIs(t, err, errAttempt)
		assert.ErrorIs(t, err, errInjectedSessionClose)
	})
}

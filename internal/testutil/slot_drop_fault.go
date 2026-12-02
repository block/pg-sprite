package testutil

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
)

// ErrInjectedCloseFailure is the error a SlotDropFault's connection returns
// from its close.
var ErrInjectedCloseFailure = errors.New("injected failure closing the connection after DROP_REPLICATION_SLOT")

// dropReplicationSlotCommand is the replication command the fault watches
// for in what a connection writes.
const dropReplicationSlotCommand = "DROP_REPLICATION_SLOT"

// SlotDropFault injects faults after a DROP_REPLICATION_SLOT at the
// network layer: installed as a connection config's BeforeConnect, it
// dials every connection through a wrapper that watches what the
// connection writes. A connection that has sent DROP_REPLICATION_SLOT is
// marked, and its close is where the faults land: by then the client has
// read the server's reply to the drop, so the server has run it, or
// refused it, whatever the close does.
//
// OnClose, when set, runs as such a connection is closed, after its socket
// is shut, so a test can act between the server's answer to the drop and
// the client's next step. With FailClose set, the close then returns
// ErrInjectedCloseFailure: the observable state of a drop the server
// answered whose connection the client failed to close. Connections that
// never send the command are untouched. The command is matched in the
// bytes written, so the fault needs a connection without TLS, which the
// suite's servers are; a test asserts DropsSent or ClosesFailed so a
// connection the fault could not read fails the test instead of passing it.
type SlotDropFault struct {
	FailClose bool
	OnClose   func()

	dropsSent    atomic.Int64
	closesFailed atomic.Int64
}

// BeforeConnect is the hook to set as a dbconn.Config's BeforeConnect.
func (f *SlotDropFault) BeforeConnect(_ context.Context, cc *pgx.ConnConfig) error {
	dialer := &net.Dialer{}
	cc.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &slotDropFaultConn{Conn: c, fault: f}, nil
	}
	return nil
}

// DropsSent is how many DROP_REPLICATION_SLOT commands the fault's
// connections have written.
func (f *SlotDropFault) DropsSent() int64 { return f.dropsSent.Load() }

// ClosesFailed is how many closes the fault has failed.
func (f *SlotDropFault) ClosesFailed() int64 { return f.closesFailed.Load() }

// slotDropFaultConn is one connection dialled under a SlotDropFault.
type slotDropFaultConn struct {
	net.Conn
	fault    *SlotDropFault
	dropSent atomic.Bool
	closed   atomic.Bool
}

func (c *slotDropFaultConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err == nil && bytes.Contains(b, []byte(dropReplicationSlotCommand)) {
		c.dropSent.Store(true)
		c.fault.dropsSent.Add(1)
	}
	return n, err
}

func (c *slotDropFaultConn) Close() error {
	err := c.Conn.Close()
	// pgconn closes the socket a second time on its way out; only the
	// first close is the one its caller sees.
	if !c.dropSent.Load() || !c.closed.CompareAndSwap(false, true) {
		return err
	}
	if c.fault.OnClose != nil {
		c.fault.OnClose()
	}
	if !c.fault.FailClose {
		return err
	}
	c.fault.closesFailed.Add(1)
	return errors.Join(ErrInjectedCloseFailure, err)
}

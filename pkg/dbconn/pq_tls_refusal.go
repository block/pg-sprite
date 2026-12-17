package dbconn

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
)

// alertHandshakeFailure is the TLS alert a server sends when it shares no
// key exchange group with the client's offer (RFC 8446, § 6.2).
const alertHandshakeFailure = tls.AlertError(40)

// remoteErrorOp is the net.OpError operation crypto/tls reports an alert
// received from the peer under.
const remoteErrorOp = "remote error"

// noGroupOfferedText is the error crypto/tls returns when a client config
// leaves it no key exchange group to offer, as the post-quantum-only offer
// does once GODEBUG=tlsmlkem=0 removes X25519MLKEM768. crypto/tls builds it
// with errors.New and exports no sentinel or type for it, so the only match
// is its text. The match is exact, and it is made only on the error the
// handshake itself returned, which crypto/tls hands back unwrapped, so no
// other error can carry the text into it.
const noGroupOfferedText = "tls: no supported elliptic curves for ECDHE"

// pqRefusalHint names what a post-quantum connection needs of the server.
const pqRefusalHint = "for the key exchange, the server must negotiate X25519MLKEM768: PostgreSQL 18 or later with the group in ssl_groups, built against a TLS library that implements it"

// classifyPQRefusalAfterConnect returns a pgconn AfterNetConnect hook that
// runs the TLS handshake of an attempt requirePQTLS held, so the two ways a
// post-quantum-only offer fails reach the caller as ErrNoPQTLS on every
// path that dials from the config: the pool's first and later connections,
// ConnectSession, and ConnectReplication. pgx otherwise leaves the
// handshake to the first write of the startup message, and its failure
// comes back as a bare write error. next is the hook the config already
// carried; it runs once the handshake has succeeded. A connection without
// TLS, a unix-domain socket, is passed on untouched. ctx carries the
// connect timeout, and the handshake is bounded by it alone: pgx stops
// watching the connection's context before it runs the hook.
func classifyPQRefusalAfterConnect(next func(context.Context, *pgconn.Config, net.Conn) (net.Conn, error)) func(context.Context, *pgconn.Config, net.Conn) (net.Conn, error) {
	return func(ctx context.Context, config *pgconn.Config, conn net.Conn) (net.Conn, error) {
		if tlsConn, ok := conn.(*tls.Conn); ok {
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				// pgconn closes the connection it gets back with an error.
				return conn, handshakeFailure(err)
			}
		}
		if next == nil {
			return conn, nil
		}
		return next(ctx, config, conn)
	}
}

// handshakeFailure is the error the hook returns for err, a failed
// handshake: ErrNoPQTLS when it is the post-quantum offer that failed,
// which no retry corrects, and otherwise err marked safe to retry. pgx
// marks a startup write that sent nothing the same way, and that write is
// where the handshake fails without the hook, so a connection dropped
// mid-handshake stays Retryable under RequirePQTLS. A handshake that runs
// past the connect timeout is not: pgx replaces any error returned at the
// deadline with its own timeout error, as it does for the startup write.
func handshakeFailure(err error) error {
	classified := classifyPQRefusal(err)
	if errors.Is(classified, ErrNoPQTLS) {
		return classified
	}
	return retryableHandshakeError{err: classified}
}

// retryableHandshakeError carries a handshake error that is not the
// post-quantum offer's refusal. The handshake ends before the startup
// message is sent, so no request reached the server and the connect is
// safe to retry.
type retryableHandshakeError struct{ err error }

func (e retryableHandshakeError) Error() string { return e.err.Error() }

func (e retryableHandshakeError) Unwrap() error { return e.err }

// SafeToRetry is the method pgconn.SafeToRetry, and so Retryable, reads.
func (retryableHandshakeError) SafeToRetry() bool { return true }

// classifyPQRefusal wraps err, the error of a handshake that offered only
// post-quantum groups, with ErrNoPQTLS when it is the offer that failed: the
// server answered it with a handshake_failure alert, or the client had no
// group left to offer. With nothing but post-quantum groups offered over
// TLS 1.3, a handshake_failure alert most often means the server shares
// none of them, but a TLS 1.3 server sends the same alert when it has no
// certificate signature scheme the client accepts, so the message names
// both; either way the requirement failed. Every other error, such as a
// certificate the client could not verify or another alert from the server,
// is returned as it came. The wrap keeps err, so the alert or the client's
// error still answers errors.As.
func classifyPQRefusal(err error) error {
	if isHandshakeFailureAlert(err) {
		return fmt.Errorf("%w: the server answered the post-quantum-only offer with a handshake_failure alert (%w): it shares no key exchange group with this client, or has no certificate signature scheme the client accepts; %s", ErrNoPQTLS, err, pqRefusalHint)
	}
	if err.Error() == noGroupOfferedText {
		return fmt.Errorf("%w: this client had no key exchange group to offer (%w): X25519MLKEM768 is disabled in this process, as GODEBUG=tlsmlkem=0 does; remove tlsmlkem=0 from GODEBUG", ErrNoPQTLS, err)
	}
	return err
}

// isHandshakeFailureAlert reports whether err is a handshake_failure alert
// the server sent. crypto/tls reports an alert received over TCP as a
// *net.OpError whose Op is remoteErrorOp and whose Err is an unexported
// alert type, and wraps a tls.AlertError only on a QUIC connection; both are
// matched. The unexported value cannot be compared by type, so it is
// compared by its rendering against tls.AlertError's, which crypto/tls
// derives from the same alert table, rather than against text of our own.
func isHandshakeFailureAlert(err error) bool {
	if alert, ok := errors.AsType[tls.AlertError](err); ok {
		return alert == alertHandshakeFailure
	}
	opErr, ok := errors.AsType[*net.OpError](err)
	if !ok || opErr.Op != remoteErrorOp {
		return false
	}
	return opErr.Err != nil && opErr.Err.Error() == alertHandshakeFailure.Error()
}

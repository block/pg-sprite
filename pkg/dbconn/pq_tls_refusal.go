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
const pqRefusalHint = "the server must negotiate X25519MLKEM768: PostgreSQL 18 or later with the group in ssl_groups, built against a TLS library that implements it"

// classifyPQRefusalAfterConnect returns a pgconn AfterNetConnect hook that
// runs the TLS handshake of an attempt requirePQTLS held, so the two ways a
// post-quantum-only offer fails reach the caller as ErrNoPQTLS on every
// path that dials from the config: the pool's first and later connections,
// ConnectSession, and ConnectReplication. pgx otherwise leaves the
// handshake to the first write of the startup message, and its failure
// comes back as a bare write error. next is the hook the config already
// carried; it runs once the handshake has succeeded. A connection without
// TLS, a unix-domain socket, is passed on untouched.
func classifyPQRefusalAfterConnect(next func(context.Context, *pgconn.Config, net.Conn) (net.Conn, error)) func(context.Context, *pgconn.Config, net.Conn) (net.Conn, error) {
	return func(ctx context.Context, config *pgconn.Config, conn net.Conn) (net.Conn, error) {
		if tlsConn, ok := conn.(*tls.Conn); ok {
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				// pgconn closes the connection it gets back with an error.
				return conn, classifyPQRefusal(err)
			}
		}
		if next == nil {
			return conn, nil
		}
		return next(ctx, config, conn)
	}
}

// classifyPQRefusal wraps err, the error of a handshake that offered only
// post-quantum groups, with ErrNoPQTLS when it is the offer that failed: the
// server answered it with a handshake_failure alert, or the client had no
// group left to offer. With nothing but post-quantum groups offered over
// TLS 1.3, a handshake_failure alert means the server shares none of them.
// Every other error, such as a certificate the client could not verify or
// another alert from the server, is returned as it came. The wrap keeps err,
// so the alert or the client's error still answers errors.As.
func classifyPQRefusal(err error) error {
	if isHandshakeFailureAlert(err) {
		return fmt.Errorf("%w: the server refused the post-quantum key exchange offer (%w); %s", ErrNoPQTLS, err, pqRefusalHint)
	}
	if err.Error() == noGroupOfferedText {
		return fmt.Errorf("%w: this client had no key exchange group to offer (%w): X25519MLKEM768 is disabled in this process, as GODEBUG=tlsmlkem=0 does; %s", ErrNoPQTLS, err, pqRefusalHint)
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

package dbconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassifyPQRefusal proves which handshake errors are the refusal of a
// post-quantum-only offer: a handshake_failure alert from the server, in the
// form crypto/tls reports one received over TCP and as a tls.AlertError, and
// the client's own error when it has no group to offer. A bad_certificate
// alert and a certificate the client could not verify are returned as they
// came.
func TestClassifyPQRefusal(t *testing.T) {
	for name, err := range map[string]error{
		"a handshake_failure alert":                   tls.AlertError(40),
		"a handshake_failure alert from the server":   &net.OpError{Op: "remote error", Err: receivedAlert(40)},
		"no group left to offer, as tlsmlkem=0 makes": errors.New("tls: no supported elliptic curves for ECDHE"),
	} {
		t.Run(name+" is ErrNoPQTLS", func(t *testing.T) {
			assertPQRefusal(t, classifyPQRefusal(err), err)
		})
	}

	for name, err := range map[string]error{
		"a bad_certificate alert":                       tls.AlertError(42),
		"a bad_certificate alert from the server":       &net.OpError{Op: "remote error", Err: receivedAlert(42)},
		"a handshake_failure alert this client sent":    &net.OpError{Op: "local error", Err: receivedAlert(40)},
		"a server certificate signed by an unknown CA":  &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
		"the no-group text inside another error's text": errors.New("dial: tls: no supported elliptic curves for ECDHE"),
	} {
		t.Run(name+" is returned as it came", func(t *testing.T) {
			assert.Equal(t, err, classifyPQRefusal(err))
		})
	}
}

// TestClassifyPQRefusalOnRealHandshakes runs the classifier on the errors
// crypto/tls itself returns, so a release that changes how it reports a
// received alert or words the no-group error fails here: a classical-only
// server's refusal and a process whose GODEBUG disables the post-quantum
// group are ErrNoPQTLS, and a server certificate the client cannot verify, or
// a bad_certificate alert from the server, is not.
func TestClassifyPQRefusalOnRealHandshakes(t *testing.T) {
	caPath, serverCert := selfSignedLocalhost(t)
	required, err := buildPoolConfig(Config{URL: "postgres://user@localhost/app", CACertPath: caPath, RequirePQTLS: true})
	require.NoError(t, err)
	client := required.ConnConfig.TLSConfig
	pq := &tls.Config{Certificates: []tls.Certificate{serverCert}}

	t.Run("a classical-only server's alert", func(t *testing.T) {
		classical := &tls.Config{Certificates: []tls.Certificate{serverCert}, CurvePreferences: []tls.CurveID{tls.X25519}}
		_, err := handshake(t, client, classical)
		assertPQRefusal(t, classifyPQRefusal(err), err)
	})

	t.Run("a server certificate the client cannot verify", func(t *testing.T) {
		_, otherCert := selfSignedLocalhost(t)
		_, err := handshake(t, client, &tls.Config{Certificates: []tls.Certificate{otherCert}})
		require.ErrorAs(t, err, new(*tls.CertificateVerificationError))
		assert.Equal(t, err, classifyPQRefusal(err))
	})

	t.Run("a server's bad_certificate alert", func(t *testing.T) {
		// Over TLS 1.2 the server judges the client's certificate before it
		// finishes the handshake, so its alert ends the client's handshake.
		// A server verifier that refuses the certificate is answered with
		// bad_certificate.
		tls12 := &tls.Config{RootCAs: client.RootCAs, ServerName: "localhost", MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCert}}
		rejecting := &tls.Config{
			Certificates: []tls.Certificate{serverCert},
			ClientAuth:   tls.RequireAnyClientCert,
			VerifyPeerCertificate: func([][]byte, [][]*x509.Certificate) error {
				return errors.New("client certificate refused")
			},
		}
		_, err := handshake(t, tls12, rejecting)
		var alert *net.OpError
		require.ErrorAs(t, err, &alert)
		require.Equal(t, "remote error", alert.Op)
		require.Equal(t, tls.AlertError(42).Error(), alert.Err.Error(), "the server sent bad_certificate")
		assert.Equal(t, err, classifyPQRefusal(err))
	})

	t.Run("GODEBUG=tlsmlkem=0 leaves no group to offer", func(t *testing.T) {
		t.Setenv("GODEBUG", "tlsmlkem=0")
		_, err := handshake(t, client, pq)
		assertPQRefusal(t, classifyPQRefusal(err), err)
	})
}

// TestRequirePQTLSClassifiesRefusalOnEveryDialPath dials a server that
// answers the SSLRequest as PostgreSQL does and then runs a real TLS
// handshake, through each path that dials from a Config. A server that
// offers only classical groups refuses the post-quantum offer, and each path
// reports ErrNoPQTLS carrying the server's alert. A server that supports the
// group but presents a certificate the client cannot verify fails as the
// certificate, not as ErrNoPQTLS.
func TestRequirePQTLSClassifiesRefusalOnEveryDialPath(t *testing.T) {
	caPath, serverCert := selfSignedLocalhost(t)
	_, otherCert := selfSignedLocalhost(t)
	classicalAddr := startTLSOnlyServer(t, &tls.Config{Certificates: []tls.Certificate{serverCert}, CurvePreferences: []tls.CurveID{tls.X25519}})
	untrustedAddr := startTLSOnlyServer(t, &tls.Config{Certificates: []tls.Certificate{otherCert}})
	configFor := func(addr string) Config {
		return Config{URL: "postgres://user@" + addr + "/app?sslmode=verify-ca&sslrootcert=" + caPath, RequirePQTLS: true}
	}

	for path, dial := range map[string]func(Config) error{
		"the pool": func(cfg Config) error {
			pool, err := NewPool(t.Context(), cfg)
			if err == nil {
				pool.Close()
			}
			return err
		},
		"a dedicated session": func(cfg Config) error {
			conn, err := ConnectSession(t.Context(), cfg)
			if err == nil {
				assert.NoError(t, conn.Close(t.Context()))
			}
			return err
		},
		"replication": func(cfg Config) error {
			conn, err := ConnectReplication(t.Context(), cfg)
			if err == nil {
				assert.NoError(t, conn.Close(t.Context()))
			}
			return err
		},
	} {
		t.Run(path+" reports a classical-only server's refusal as ErrNoPQTLS", func(t *testing.T) {
			err := dial(configFor(classicalAddr))
			require.ErrorIs(t, err, ErrNoPQTLS)
			assert.ErrorContains(t, err, "X25519MLKEM768")
			assert.ErrorContains(t, err, "ssl_groups")
			var alert *net.OpError
			require.ErrorAs(t, err, &alert)
			assert.Equal(t, "remote error", alert.Op, "the server's alert is still carried")
			assert.False(t, Retryable(err), "no retry makes the server negotiate the group")
		})
		t.Run(path+" reports an unverifiable certificate as itself", func(t *testing.T) {
			err := dial(configFor(untrustedAddr))
			require.ErrorAs(t, err, new(x509.UnknownAuthorityError))
			assert.NotErrorIs(t, err, ErrNoPQTLS)
		})
	}
}

// TestRequirePQTLSKeepsAHandshakeDropRetryable dials a server that accepts
// the SSLRequest and closes the connection, as a restarting server or a
// failover does mid-handshake. The connect fails before the startup message
// is sent, so it is as safe to retry as it is without the requirement, and
// it is not ErrNoPQTLS.
func TestRequirePQTLSKeepsAHandshakeDropRetryable(t *testing.T) {
	caPath, _ := selfSignedLocalhost(t)
	addr := startSSLServer(t, func(context.Context, net.Conn) {})
	_, err := ConnectSession(t.Context(), Config{
		URL:          "postgres://user@" + addr + "/app?sslmode=verify-ca&sslrootcert=" + caPath,
		RequirePQTLS: true,
	})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNoPQTLS)
	assert.True(t, Retryable(err), "a connection dropped during the handshake is transient")
}

// TestRequirePQTLSBoundsAStalledHandshakeByConnectTimeout dials a server
// that accepts the SSLRequest and then never answers the handshake. pgx
// stops watching the connect's context before the handshake hook runs, so
// the hook's own use of it is what returns the connect at ConnectTimeout.
func TestRequirePQTLSBoundsAStalledHandshakeByConnectTimeout(t *testing.T) {
	caPath, _ := selfSignedLocalhost(t)
	addr := startSSLServer(t, func(_ context.Context, conn net.Conn) {
		_, _ = io.Copy(io.Discard, conn) // read until the client gives up and closes
	})
	cfg := Config{
		URL:            "postgres://user@" + addr + "/app?sslmode=verify-ca&sslrootcert=" + caPath,
		RequirePQTLS:   true,
		ConnectTimeout: 500 * time.Millisecond,
	}
	done := make(chan error, 1)
	go func() {
		conn, err := ConnectSession(t.Context(), cfg)
		if err == nil {
			assert.NoError(t, conn.Close(t.Context()))
		}
		done <- err
	}()
	const unbounded = 5 * time.Second
	select {
	case err := <-done:
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrNoPQTLS)
	case <-time.After(unbounded):
		t.Fatal("the handshake is not bounded by ConnectTimeout")
	}
}

// TestRequirePQTLSRunsTheAfterNetConnectHookABeforeConnectInstalls dials a
// server that completes the post-quantum handshake and then closes, with a
// BeforeConnect that installs its own AfterNetConnect hook. The handshake
// hook runs that hook once the handshake succeeds, so it still runs under
// the requirement.
func TestRequirePQTLSRunsTheAfterNetConnectHookABeforeConnectInstalls(t *testing.T) {
	caPath, serverCert := selfSignedLocalhost(t)
	addr := startTLSOnlyServer(t, &tls.Config{Certificates: []tls.Certificate{serverCert}})
	var calls atomic.Int32
	_, err := ConnectSession(t.Context(), Config{
		URL:          "postgres://user@" + addr + "/app?sslmode=verify-ca&sslrootcert=" + caPath,
		RequirePQTLS: true,
		BeforeConnect: func(_ context.Context, cc *pgx.ConnConfig) error {
			cc.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
				calls.Add(1)
				return conn, nil
			}
			return nil
		},
	})
	require.Error(t, err, "the server closes after the handshake, so the connect fails after the hook ran")
	assert.NotErrorIs(t, err, ErrNoPQTLS, "the handshake negotiated the group")
	assert.Equal(t, int32(1), calls.Load(), "the hook BeforeConnect installed must run")
}

// receivedAlert stands in for the unexported alert value crypto/tls puts in
// the *net.OpError of an alert it received over TCP: an error that is not a
// tls.AlertError and renders as the alert does.
func receivedAlert(code tls.AlertError) error {
	return errors.New(code.Error())
}

// assertPQRefusal asserts got is ErrNoPQTLS wrapping cause and names the
// group. A refusal the server sent names the server setting too, and one
// the client's GODEBUG caused names that setting instead, since no server
// change helps it.
func assertPQRefusal(t *testing.T, got, cause error) {
	t.Helper()
	require.ErrorIs(t, got, ErrNoPQTLS)
	require.ErrorIs(t, got, cause)
	assert.ErrorContains(t, got, "X25519MLKEM768")
	if cause.Error() == noGroupOfferedText {
		assert.ErrorContains(t, got, "remove tlsmlkem=0 from GODEBUG")
		assert.NotContains(t, got.Error(), "ssl_groups")
		return
	}
	assert.ErrorContains(t, got, "ssl_groups")
	assert.ErrorContains(t, got, "no certificate signature scheme", "the alert has another cause than the group")
}

// startTLSOnlyServer listens on 127.0.0.1 and answers each connection as a
// PostgreSQL server does up to the end of the TLS handshake: it accepts the
// SSLRequest, runs the handshake with config, and closes the connection.
// It returns the address it listens on.
func startTLSOnlyServer(t *testing.T, config *tls.Config) string {
	t.Helper()
	return startSSLServer(t, func(ctx context.Context, conn net.Conn) {
		_ = tls.Server(conn, config).HandshakeContext(ctx) // the client's error is the one under test
	})
}

// startSSLServer listens on 127.0.0.1, accepts each connection's
// SSLRequest as a PostgreSQL server does, and then hands the connection to
// afterSSL, closing it once afterSSL returns. It returns the address it
// listens on.
func startSSLServer(t *testing.T, afterSSL func(context.Context, net.Conn)) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx := t.Context()
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener is closed at cleanup
			}
			wg.Go(func() { serveSSLRequest(ctx, conn, afterSSL) })
		}
	})
	t.Cleanup(func() {
		assert.NoError(t, ln.Close())
		wg.Wait()
	})
	return ln.Addr().String()
}

// serveSSLRequest accepts conn's SSLRequest and hands conn to afterSSL,
// within a deadline and for as long as ctx lasts.
func serveSSLRequest(ctx context.Context, conn net.Conn, afterSSL func(context.Context, net.Conn)) {
	defer func() {
		_ = conn.Close() // the client's error is the one under test
	}()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return
	}
	sslRequest := make([]byte, 8)
	if _, err := io.ReadFull(conn, sslRequest); err != nil {
		return
	}
	if _, err := conn.Write([]byte{'S'}); err != nil {
		return
	}
	afterSSL(ctx, conn)
}

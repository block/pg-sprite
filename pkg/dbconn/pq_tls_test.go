package dbconn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRequirePQTLSRefusesAttemptsItCannotProtect proves a connection string
// whose attempts could connect in plaintext or without verifying the server
// is refused before anything is dialed: a man in the middle could otherwise
// downgrade the connection or run a post-quantum handshake of its own.
func TestRequirePQTLSRefusesAttemptsItCannotProtect(t *testing.T) {
	for name, url := range map[string]string{
		"sslmode=disable connects in plaintext":          "postgres://user@db.example.com/app?sslmode=disable",
		"sslmode=prefer falls back to plaintext":         "postgres://user@db.example.com/app?sslmode=prefer",
		"sslmode=require does not verify the server":     "postgres://user@db.example.com/app?sslmode=require",
		"an RDS endpoint with sslmode=require":           "postgres://user@" + rdsWriterHost + "/app?sslmode=require",
		"a second host that falls back to plaintext too": "postgres://user@db.example.com,db2.example.com/app?sslmode=allow",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := buildPoolConfig(Config{URL: url, RequirePQTLS: true})
			require.ErrorIs(t, err, ErrPQTLSNeedsVerifiedTLS)
		})
	}
}

// TestRequirePQTLSHoldsEveryVerifiedAttempt proves each attempt of a verified
// multi-host connection string offers only the post-quantum group over TLS
// 1.3, and that the same string without the option keeps Go's defaults.
func TestRequirePQTLSHoldsEveryVerifiedAttempt(t *testing.T) {
	url := "postgres://user@" + rdsWriterHost + ":5432," + rdsReplicaHost + ":5433/app"

	pc, err := buildPoolConfig(Config{URL: url, RequirePQTLS: true})
	require.NoError(t, err)
	cc := pc.ConnConfig.Config
	require.Len(t, cc.Fallbacks, 1)
	for _, c := range []*tls.Config{cc.TLSConfig, cc.Fallbacks[0].TLSConfig} {
		assert.Equal(t, uint16(tls.VersionTLS13), c.MinVersion)
		assert.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, c.CurvePreferences)
		assert.NotNil(t, c.VerifyConnection)
	}

	plain, err := buildPoolConfig(Config{URL: url})
	require.NoError(t, err)
	assert.Nil(t, plain.ConnConfig.TLSConfig.CurvePreferences)
	assert.Nil(t, plain.ConnConfig.TLSConfig.VerifyConnection)
}

// TestRequirePQTLSHandshake runs the TLS config the pool would dial against
// a real crypto/tls server: a server that supports the post-quantum group
// connects, and a classical-only server is refused. With the option off, the
// same classical server is accepted.
func TestRequirePQTLSHandshake(t *testing.T) {
	caPath, serverCert := selfSignedLocalhost(t)
	url := "postgres://user@localhost/app"

	required, err := buildPoolConfig(Config{URL: url, CACertPath: caPath, RequirePQTLS: true})
	require.NoError(t, err)
	optional, err := buildPoolConfig(Config{URL: url, CACertPath: caPath})
	require.NoError(t, err)

	pq := &tls.Config{Certificates: []tls.Certificate{serverCert}}
	classical := &tls.Config{Certificates: []tls.Certificate{serverCert}, CurvePreferences: []tls.CurveID{tls.X25519}}

	state, err := handshake(t, required.ConnConfig.TLSConfig, pq)
	require.NoError(t, err)
	assert.Equal(t, tls.X25519MLKEM768, state.CurveID)

	_, err = handshake(t, required.ConnConfig.TLSConfig, classical)
	var refused *net.OpError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "remote error", refused.Op, "the classical-only server refuses the post-quantum-only offer")

	state, err = handshake(t, optional.ConnConfig.TLSConfig, classical)
	require.NoError(t, err)
	assert.Equal(t, tls.X25519, state.CurveID)
	assert.True(t, state.HelloRetryRequest, "the default client sends no X25519 share, so the classical server asks for one")
}

// TestRequirePQTLSChecksTheNegotiatedGroup proves the post-handshake check
// refuses a classical group with ErrNoPQTLS and still runs a verifier the
// attempt already carried.
func TestRequirePQTLSChecksTheNegotiatedGroup(t *testing.T) {
	ran := false
	c := &tls.Config{VerifyConnection: func(tls.ConnectionState) error { ran = true; return nil }}
	holdToPQGroups(c)

	require.ErrorIs(t, c.VerifyConnection(tls.ConnectionState{CurveID: tls.X25519}), ErrNoPQTLS)
	assert.False(t, ran, "a refused group stops before the caller's verifier")

	require.NoError(t, c.VerifyConnection(tls.ConnectionState{CurveID: tls.X25519MLKEM768}))
	assert.True(t, ran)
}

// TestRequirePQTLSHoldsWhatABeforeConnectHookLeaves proves a BeforeConnect
// hook cannot turn the requirement off. A hook that replaces the TLS config
// with one that verifies the server has it held to the post-quantum group
// before the pool dials; one that replaces it with a config that does not
// verify the server is refused on every path that dials from a Config, the
// pool, a dedicated session, and replication, before anything is dialed.
func TestRequirePQTLSHoldsWhatABeforeConnectHookLeaves(t *testing.T) {
	caPath, _ := selfSignedLocalhost(t)
	withHook := func(replacement *tls.Config) Config {
		return Config{
			URL:          "postgres://user@localhost/app",
			CACertPath:   caPath,
			RequirePQTLS: true,
			BeforeConnect: func(_ context.Context, cc *pgx.ConnConfig) error {
				cc.TLSConfig = replacement
				return nil
			},
		}
	}

	t.Run("a replacement that verifies the server is held", func(t *testing.T) {
		pc, err := buildPoolConfig(withHook(&tls.Config{ServerName: "localhost"}))
		require.NoError(t, err)
		cc := pc.ConnConfig.Copy()
		require.NoError(t, pc.BeforeConnect(t.Context(), cc))
		assert.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, cc.TLSConfig.CurvePreferences)
		assert.Equal(t, uint16(tls.VersionTLS13), cc.TLSConfig.MinVersion)
		require.ErrorIs(t, cc.TLSConfig.VerifyConnection(tls.ConnectionState{CurveID: tls.X25519}), ErrNoPQTLS)
	})

	unverified := withHook(&tls.Config{ServerName: "localhost", InsecureSkipVerify: true})
	t.Run("an unverified replacement is refused by the pool", func(t *testing.T) {
		pc, err := buildPoolConfig(unverified)
		require.NoError(t, err)
		require.ErrorIs(t, pc.BeforeConnect(t.Context(), pc.ConnConfig.Copy()), ErrPQTLSNeedsVerifiedTLS)
	})
	t.Run("an unverified replacement is refused by a dedicated session", func(t *testing.T) {
		_, err := ConnectSession(t.Context(), unverified)
		require.ErrorIs(t, err, ErrPQTLSNeedsVerifiedTLS)
	})
	t.Run("an unverified replacement is refused by replication", func(t *testing.T) {
		_, err := ConnectReplication(t.Context(), unverified)
		require.ErrorIs(t, err, ErrPQTLSNeedsVerifiedTLS)
	})
}

// TestRequirePQTLSLeavesSocketsAndAcceptsVerifyCA proves the attempts the
// requirement must not refuse: a unix-domain socket, which PostgreSQL never
// serves over TLS and which never leaves the host, alone or beside a
// verified network host, and verify-ca, which pgx implements with a peer
// verifier in place of the default chain check.
func TestRequirePQTLSLeavesSocketsAndAcceptsVerifyCA(t *testing.T) {
	caPath, _ := selfSignedLocalhost(t)
	for name, url := range map[string]string{
		"a unix socket stays without TLS":      "postgres://user@/app?host=/var/run/postgresql",
		"a socket beside a verified host":      "postgres://user@/app?host=/var/run/postgresql,db.example.com&sslmode=verify-full",
		"verify-ca verifies through the chain": "postgres://user@localhost/app?sslmode=verify-ca&sslrootcert=" + caPath,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := buildPoolConfig(Config{URL: url, RequirePQTLS: true})
			require.NoError(t, err)
		})
	}
}

// TestRequirePQTLSRefusesAttemptsThatCannotOfferPQ proves an attempt capped
// below TLS 1.3, or offering only classical groups, is refused with
// ErrNoPQTLS, and that holding a mixed offer keeps only its post-quantum
// group.
func TestRequirePQTLSRefusesAttemptsThatCannotOfferPQ(t *testing.T) {
	target := hostPort{"db.example.com", 5432}
	require.ErrorIs(t, checkPQTLSAttempt(target, &tls.Config{MaxVersion: tls.VersionTLS12}), ErrNoPQTLS)
	require.ErrorIs(t, checkPQTLSAttempt(target, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}), ErrNoPQTLS)

	mixed := &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.X25519MLKEM768}}
	holdToPQGroups(mixed)
	assert.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, mixed.CurvePreferences)
}

// handshake runs one TLS handshake between client and server over a
// loopback TCP connection and returns the client's view of it. The
// connection is buffered, as a real one is: a server that answers the
// client's key shares with a HelloRetryRequest writes while the client is
// also writing, which an unbuffered net.Pipe would deadlock on.
func handshake(t *testing.T, client, server *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	clientConn, serverConn := loopbackPair(t)
	t.Cleanup(func() {
		_ = clientConn.Close() // redundant safety closer: each side closes its end after the handshake
		_ = serverConn.Close()
	})
	deadline := time.Now().Add(10 * time.Second)
	require.NoError(t, clientConn.SetDeadline(deadline))
	require.NoError(t, serverConn.SetDeadline(deadline))

	ctx := t.Context()
	srv := tls.Server(serverConn, server)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.HandshakeContext(ctx) // the client's error is the one under test
		_ = serverConn.Close()
	}()
	cli := tls.Client(clientConn, client.Clone())
	err := cli.HandshakeContext(ctx)
	state := cli.ConnectionState()
	_ = clientConn.Close()
	<-done
	return state, err
}

// loopbackPair returns the two ends of one TCP connection on 127.0.0.1.
func loopbackPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, ln.Close())
	}()
	// The accept's outcome is sent back and judged here, so no testing.T
	// method runs from a goroutine that can outlive the test.
	type acceptResult struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, err := ln.Accept()
		accepted <- acceptResult{conn, err}
	}()
	var d net.Dialer
	client, err = d.DialContext(t.Context(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	a := <-accepted
	require.NoError(t, a.err)
	return client, a.conn
}

// selfSignedLocalhost writes a self-signed CA certificate for localhost to a
// temporary file and returns its path and the matching server certificate.
func selfSignedLocalhost(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		DNSNames:              []string{"localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

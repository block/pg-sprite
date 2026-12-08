package dbconn

import (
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

// handshake runs one TLS handshake between client and server over an
// in-memory connection and returns the client's view of it.
func handshake(t *testing.T, client, server *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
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

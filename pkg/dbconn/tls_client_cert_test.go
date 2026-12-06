package dbconn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"maps"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// clientCertsPresented connects with cc, sending every dial to one local TLS
// server that asks for a client certificate, and returns, for each server
// name an attempt asked for, whether that attempt presented a certificate.
//
// The server's certificate is issued for every host in hosts by a CA made
// here. Each attempt's roots are pointed at that CA on the attempt's own
// config, so the attempt keeps everything else pgx and configureTLS gave it,
// and the handshake shows what a real connection would send. The server
// closes each connection after its handshake, so the connect fails and pgx
// moves on to the next attempt.
func clientCertsPresented(t *testing.T, cc *pgconn.Config, hosts ...string) map[string]bool {
	t.Helper()
	ca, caKey := newTestCA(t)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	attempts := []*tls.Config{cc.TLSConfig}
	for _, fb := range cc.Fallbacks {
		attempts = append(attempts, fb.TLSConfig)
	}
	for _, c := range attempts {
		require.NotNil(t, c)
		c.RootCAs = roots
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{newServerCert(t, ca, caKey, hosts)},
		ClientAuth:   tls.RequestClientCert,
		NextProtos:   []string{"postgresql"},
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	var (
		mu        sync.Mutex
		presented = map[string]bool{}
		wg        sync.WaitGroup
	)
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			tc := conn.(*tls.Conn)
			if tc.HandshakeContext(t.Context()) == nil {
				state := tc.ConnectionState()
				mu.Lock()
				presented[state.ServerName] = len(state.PeerCertificates) > 0
				mu.Unlock()
			}
			if err := tc.Close(); err != nil {
				t.Logf("close test TLS connection: %v", err)
			}
		}
	})
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Logf("close test TLS listener: %v", err)
		}
		wg.Wait()
	})

	cc.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cc.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := pgconn.ConnectConfig(ctx, cc)
	if conn != nil {
		require.NoError(t, conn.Close(context.WithoutCancel(ctx)))
	}
	require.Error(t, err, "the test server closes every connection after its handshake")
	require.False(t, errors.Is(err, context.DeadlineExceeded), "every attempt reached the server: %v", err)

	mu.Lock()
	defer mu.Unlock()
	return maps.Clone(presented)
}

// newTestCA returns a self-signed CA certificate and its key.
func newTestCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return ca, key
}

// newServerCert returns a server certificate for hosts issued by ca.
func newServerCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, hosts []string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hosts[0]},
		DNSNames:     hosts,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

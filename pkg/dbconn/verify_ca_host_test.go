package dbconn

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// verifyCASystemRootsEnv marks the child process in which
// TestVerifyCAWithoutRootsChecksTheHostName replaces the system roots.
const verifyCASystemRootsEnv = "PGSPRITE_TEST_VERIFY_CA_SYSTEM_ROOTS"

// TestVerifyCAWithoutRootsChecksTheHostName proves that sslmode=verify-ca
// with no root certificate, which trusts the system roots, refuses a trusted
// certificate issued for another host. Anyone can get such a certificate for
// a host they control, so accepting it would let them impersonate the server.
//
// A process loads its system roots once and has no way to put them back, so
// the handshakes run in a child process whose only system root is a CA made
// for the test.
func TestVerifyCAWithoutRootsChecksTheHostName(t *testing.T) {
	if os.Getenv(verifyCASystemRootsEnv) == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		// HOME is empty so that no ~/.postgresql/root.crt supplies a root.
		// The GODEBUG setting makes the fallback roots replace the platform's.
		child.Env = append(os.Environ(),
			verifyCASystemRootsEnv+"=1",
			"HOME="+t.TempDir(),
			"GODEBUG=x509usefallbackroots=1",
		)
		out, err := child.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	clearSSLEnv(t)
	ca, caKey := newTestCA(t)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	x509.SetFallbackRoots(roots)
	rightHost := newServerCert(t, ca, caKey, []string{"db.example.com"})
	otherHost := newServerCert(t, ca, caKey, []string{"other.example.com"})

	const verifyCA = "postgres://user@db.example.com/app?sslmode=verify-ca"

	err := handshakeFromURL(t, verifyCA, otherHost)
	var hostnameErr x509.HostnameError
	require.ErrorAs(t, err, &hostnameErr)
	assert.Equal(t, "db.example.com", hostnameErr.Host)

	require.NoError(t, handshakeFromURL(t, verifyCA, rightHost),
		"the CA is a system root, so a certificate for the right host is trusted")

	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), 0o600))
	require.NoError(t, handshakeFromURL(t, verifyCA+"&sslrootcert="+caPath, otherHost),
		"with a root certificate named, verify-ca checks the chain and not the host name")
}

// handshakeFromURL runs the TLS handshake a pool opened with url makes against
// a server that presents serverCert, and returns the client's error.
func handshakeFromURL(t *testing.T, url string, serverCert tls.Certificate) error {
	t.Helper()
	pc, err := buildPoolConfig(Config{URL: url})
	require.NoError(t, err)
	_, err = handshake(t, pc.ConnConfig.TLSConfig, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS12,
	})
	return err
}

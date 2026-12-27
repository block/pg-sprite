package dbconn

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrNoPQTLS reports a connection that Config.RequirePQTLS refused: its TLS
// handshake did not negotiate a hybrid post-quantum key exchange, because the
// server negotiated a classical group, the server refused the post-quantum
// offer with a handshake_failure alert, or this process could not offer a
// post-quantum group at all.
var ErrNoPQTLS = errors.New("post-quantum TLS required but the connection did not negotiate a post-quantum key exchange")

// ErrPQTLSNeedsVerifiedTLS reports a connection string that Config.RequirePQTLS
// cannot hold to a post-quantum key exchange: one of its network attempts
// would connect without TLS, or with TLS that does not authenticate the
// server. Without server authentication a man in the middle can terminate
// TLS with a post-quantum handshake of its own, so the requirement would
// protect nothing.
var ErrPQTLSNeedsVerifiedTLS = errors.New("post-quantum TLS requires every connection attempt to use TLS that verifies the server certificate (sslmode=verify-full or verify-ca, or a CA bundle)")

// isPQGroup reports whether id is a hybrid post-quantum key exchange.
func isPQGroup(id tls.CurveID) bool {
	switch id {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024:
		return true
	default:
		return false
	}
}

// requirePQTLS holds every network connection attempt of cc to a hybrid
// post-quantum key exchange. Each attempt's TLS config is edited in place,
// since pgx ties the sslcert / sslkey certificate to it: TLS 1.3 at least,
// only post-quantum groups offered, and the negotiated group checked once
// the handshake has chosen it, refusing the connection with ErrNoPQTLS.
// cc's AfterNetConnect hook is wrapped to run the handshake itself, so a
// server's refusal of the offer is reported as ErrNoPQTLS too
// (classifyPQRefusalAfterConnect).
//
// It runs after configureTLS, so it judges the attempts that will actually be
// dialed. An attempt that could connect in plaintext or without verifying
// the server is refused with ErrPQTLSNeedsVerifiedTLS before any attempt is
// changed. A unix-domain socket attempt is left without TLS: PostgreSQL does
// not offer TLS over a socket, and the socket never leaves the host.
func requirePQTLS(cc *pgconn.Config) error {
	type attempt struct {
		target hostPort
		tls    *tls.Config
	}
	attempts := []attempt{{hostPort{cc.Host, cc.Port}, cc.TLSConfig}}
	for _, fb := range cc.Fallbacks {
		attempts = append(attempts, attempt{hostPort{fb.Host, fb.Port}, fb.TLSConfig})
	}
	var network []*tls.Config
	for _, a := range attempts {
		if isUnixSocket(a.target) {
			continue
		}
		if err := checkPQTLSAttempt(a.target, a.tls); err != nil {
			return err
		}
		network = append(network, a.tls)
	}
	for _, c := range network {
		holdToPQGroups(c)
	}
	cc.AfterNetConnect = classifyPQRefusalAfterConnect(cc.AfterNetConnect)
	return nil
}

// runBeforeConnect runs cfg's BeforeConnect hook on cc, the copy of the
// connection's config about to be dialed, and, when cfg requires
// post-quantum TLS, holds what the hook left to it again: a hook that
// replaced a TLS config, or added a fallback, would otherwise dial it
// unchecked. A config the hook left as it was is held a second time, which
// checks the negotiated group twice and wraps the handshake hook twice, the
// inner one finding the handshake done, and changes nothing else.
func runBeforeConnect(ctx context.Context, cfg Config, cc *pgx.ConnConfig) error {
	if err := cfg.BeforeConnect(ctx, cc); err != nil {
		return err
	}
	if cfg.RequirePQTLS {
		return requirePQTLS(&cc.Config)
	}
	return nil
}

// checkPQTLSAttempt refuses an attempt that a post-quantum requirement could
// not protect.
func checkPQTLSAttempt(target hostPort, c *tls.Config) error {
	if c == nil {
		return fmt.Errorf("%w: the attempt at %s:%d connects without TLS", ErrPQTLSNeedsVerifiedTLS, target.host, target.port)
	}
	if !verifiesServer(c) {
		return fmt.Errorf("%w: the attempt at %s:%d does not verify the server certificate", ErrPQTLSNeedsVerifiedTLS, target.host, target.port)
	}
	if c.MaxVersion != 0 && c.MaxVersion < tls.VersionTLS13 {
		return fmt.Errorf("%w: the attempt at %s:%d caps TLS below 1.3, which has no post-quantum key exchange", ErrNoPQTLS, target.host, target.port)
	}
	if len(c.CurvePreferences) > 0 && !slices.ContainsFunc(c.CurvePreferences, isPQGroup) {
		return fmt.Errorf("%w: the attempt at %s:%d offers no post-quantum key exchange group", ErrNoPQTLS, target.host, target.port)
	}
	return nil
}

// verifiesServer reports whether c authenticates the server: through the
// default chain and host name verification, or through a peer verifier
// installed in its place, which is how pgx implements sslmode=verify-ca.
func verifiesServer(c *tls.Config) bool {
	return !c.InsecureSkipVerify || c.VerifyPeerCertificate != nil || c.VerifyConnection != nil
}

// holdToPQGroups edits c to offer only post-quantum key exchange groups over
// TLS 1.3 and to refuse a handshake that negotiated anything else. A verifier
// c already carries still runs after the check.
func holdToPQGroups(c *tls.Config) {
	c.MinVersion = tls.VersionTLS13
	groups := slices.DeleteFunc(slices.Clone(c.CurvePreferences), func(id tls.CurveID) bool { return !isPQGroup(id) })
	if len(groups) == 0 {
		// The connection string named no post-quantum group of its own: offer
		// the hybrid group a post-quantum capable PostgreSQL server accepts.
		groups = []tls.CurveID{tls.X25519MLKEM768}
	}
	c.CurvePreferences = groups
	verify := c.VerifyConnection
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if !isPQGroup(cs.CurveID) {
			return fmt.Errorf("%w: the server negotiated %s", ErrNoPQTLS, cs.CurveID)
		}
		if verify != nil {
			return verify(cs)
		}
		return nil
	}
}

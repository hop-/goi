// Package testutil holds helpers shared by goi's tests: TLS certificates,
// free ports and a fake clock. It is imported only from _test.go files.
package testutil

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hop-/goi/internal/server"
)

// Cert is a self-signed test certificate: the PEM files on disk, the
// loaded pair, and a pool that trusts it.
type Cert struct {
	CertFile, KeyFile string
	CertPEM, KeyPEM   []byte
	TLS               tls.Certificate
	Pool              *x509.CertPool
}

// ServerTLS returns a server tls.Config with the certificate.
func (c Cert) ServerTLS() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{c.TLS}, MinVersion: tls.VersionTLS12}
}

// ClientTLS returns a client tls.Config that trusts only the certificate.
func (c Cert) ClientTLS() *tls.Config {
	return &tls.Config{RootCAs: c.Pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}
}

// SelfSignedCert generates a certificate for localhost, 127.0.0.1 and ::1
// (plus hosts) and writes cert.pem and key.pem to a temporary directory
// removed with the test.
func SelfSignedCert(tb testing.TB, hosts ...string) Cert {
	tb.Helper()
	certPEM, keyPEM, err := server.SelfSignedPEM(hosts, time.Hour)
	if err != nil {
		tb.Fatalf("generating a test certificate: %v", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		tb.Fatalf("loading the test certificate: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		tb.Fatal("adding the test certificate to a pool: no certificate found")
	}
	dir := tb.TempDir()
	c := Cert{
		CertFile: filepath.Join(dir, "cert.pem"),
		KeyFile:  filepath.Join(dir, "key.pem"),
		CertPEM:  certPEM,
		KeyPEM:   keyPEM,
		TLS:      pair,
		Pool:     pool,
	}
	if err := os.WriteFile(c.CertFile, certPEM, 0o600); err != nil {
		tb.Fatalf("writing %s: %v", c.CertFile, err)
	}
	if err := os.WriteFile(c.KeyFile, keyPEM, 0o600); err != nil {
		tb.Fatalf("writing %s: %v", c.KeyFile, err)
	}
	return c
}

// FreeTCPPort returns a TCP port on 127.0.0.1 that was free a moment ago.
// Another process may take it before the test binds it; prefer port 0 and
// the bound address where the code allows it.
func FreeTCPPort(tb testing.TB) int {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("finding a free TCP port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// FreeUDPPort returns a UDP port on 127.0.0.1 that was free a moment ago,
// with FreeTCPPort's caveat.
func FreeUDPPort(tb testing.TB) int {
	tb.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("finding a free UDP port: %v", err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// FreePort returns a port on 127.0.0.1 that was free for both TCP and UDP a
// moment ago, for a server that listens on the same port with both (TCP
// and QUIC), with FreeTCPPort's caveat.
func FreePort(tb testing.TB) int {
	tb.Helper()
	for range 50 {
		port := FreeTCPPort(tb)
		pc, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			pc.Close()
			return port
		}
	}
	tb.Fatal("finding a port free for both TCP and UDP: none after 50 tries")
	return 0
}

package testutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestSelfSignedCert(t *testing.T) {
	c := SelfSignedCert(t, "example.test", "10.1.2.3")
	for _, f := range []string{c.CertFile, c.KeyFile} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		t.Fatalf("files don't load: %v", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"localhost", "127.0.0.1", "::1", "example.test", "10.1.2.3"} {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Errorf("certificate doesn't cover %s: %v", host, err)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: c.Pool}); err != nil {
		t.Errorf("pool doesn't trust the certificate: %v", err)
	}
}

// TestCertTLSHandshake: the server and client configs complete a verified
// TLS handshake.
func TestCertTLSHandshake(t *testing.T) {
	c := SelfSignedCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", c.ServerTLS())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- conn.(*tls.Conn).Handshake()
	}()
	conn, err := tls.Dial("tcp", ln.Addr().String(), c.ClientTLS())
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	conn.Close()
	if err := <-done; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
}

func TestFreePorts(t *testing.T) {
	tcp := FreeTCPPort(t)
	if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp))); err != nil {
		t.Errorf("FreeTCPPort %d not bindable: %v", tcp, err)
	} else {
		ln.Close()
	}
	udp := FreeUDPPort(t)
	if pc, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(udp))); err != nil {
		t.Errorf("FreeUDPPort %d not bindable: %v", udp, err)
	} else {
		pc.Close()
	}
	both := FreePort(t)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(both)))
	if err != nil {
		t.Fatalf("FreePort %d not bindable for TCP: %v", both, err)
	}
	defer ln.Close()
	pc, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(both)))
	if err != nil {
		t.Fatalf("FreePort %d not bindable for UDP: %v", both, err)
	}
	pc.Close()
	for _, p := range []int{tcp, udp, both} {
		if p <= 0 || p > 65535 {
			t.Errorf("port %d out of range", p)
		}
	}
}

// fatalTB is a testing.TB whose Fatal/Fatalf record the message and end
// the calling goroutine, as the real ones do, and whose TempDir is dir.
type fatalTB struct {
	testing.TB
	dir string
	msg string
}

func (tb *fatalTB) Helper()           {}
func (tb *fatalTB) TempDir() string   { return tb.dir }
func (tb *fatalTB) Fatal(args ...any) { tb.msg = fmt.Sprint(args...); runtime.Goexit() }
func (tb *fatalTB) Fatalf(format string, args ...any) {
	tb.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// TestSelfSignedCertWriteFails: a certificate or key that can't be written
// fails the test with the file named, rather than returning paths that
// don't exist.
func TestSelfSignedCertWriteFails(t *testing.T) {
	keyBlocked := t.TempDir()
	if err := os.Mkdir(filepath.Join(keyBlocked, "key.pem"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, dir, want string }{
		{"cert", filepath.Join(t.TempDir(), "missing"), "cert.pem"},
		{"key", keyBlocked, "key.pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := &fatalTB{TB: t, dir: tc.dir}
			done := make(chan struct{})
			go func() {
				defer close(done)
				SelfSignedCert(tb)
			}()
			<-done
			if !strings.Contains(tb.msg, tc.want) {
				t.Errorf("Fatalf message = %q, want %s named", tb.msg, tc.want)
			}
		})
	}
}

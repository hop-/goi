package app

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
)

const maxFrame = 8 << 20

// AC-12, R-26: with no handler given, the app serves the wire protocol
// over the broker on QUIC, TCP and TCP+TLS (TLS_CERT/TLS_KEY set), reports
// its version in Welcome, and on shutdown sends GoAway before Run returns.
func TestWireProtocolEndToEnd(t *testing.T) {
	for _, transport := range []string{server.TransportTCP, server.TransportTLS, server.TransportQUIC} {
		t.Run(transport, func(t *testing.T) {
			c := testConfig(t)
			var cert testutil.Cert
			if transport == server.TransportTLS {
				cert = testutil.SelfSignedCert(t)
				c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
			}
			a, err := New(c, nil, slog.New(slog.DiscardHandler), WithVersion("v1.2.3"))
			if err != nil {
				t.Fatal(err)
			}
			cancel, res := start(t, a)
			var s wire.Stream
			switch transport {
			case server.TransportTCP:
				c, err := net.Dial("tcp", addrOf(t, a, transport))
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				s = c
			case server.TransportTLS:
				c, err := tls.Dial("tcp", addrOf(t, a, transport), cert.ClientTLS())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				s = c
			default:
				q := dialQUIC(t, addrOf(t, a, transport), &tls.Config{InsecureSkipVerify: true})
				s = q
			}
			w, err := wire.ClientHandshake(s, &goiv1.Hello{ClientName: "e2e"}, maxFrame)
			if err != nil {
				t.Fatal(err)
			}
			if w.GetServerVersion() != "v1.2.3" || w.GetMaxMessageBytes() != 1<<20 || w.GetIdleTimeoutMs() != 60000 {
				t.Fatalf("Welcome = %v", w)
			}
			call := func(id uint64, f *goiv1.Frame) *goiv1.Frame {
				t.Helper()
				f.RequestId = id
				if err := wire.WriteFrame(s, f, maxFrame); err != nil {
					t.Fatal(err)
				}
				got, err := wire.ReadFrame(s, maxFrame)
				if err != nil || got.GetRequestId() != id {
					t.Fatalf("answer = %v, %v", got, err)
				}
				return got
			}
			call(1, &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t", Messages: []*goiv1.NewMessage{{Payload: []byte("x")}}}}})
			f := call(2, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g"}}})
			if ds := f.GetFetchResult().GetDeliveries(); len(ds) != 1 || string(ds[0].GetPayload()) != "x" {
				t.Fatalf("Fetch = %v", f)
			}

			begin := time.Now()
			cancel()
			f, err = wire.ReadFrame(s, maxFrame)
			if err != nil || f.GetGoAway().GetReason() != goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN {
				t.Fatalf("after shutdown: %v, %v", f, err)
			}
			if q, ok := s.(quicStream); ok {
				_ = q.conn.CloseWithError(0, "")
			}
			select {
			case err := <-res:
				if err != nil {
					t.Fatalf("Run = %v", err)
				}
			case <-time.After(StopTimeout):
				t.Fatal("Run didn't return within 10s")
			}
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("shutdown took %v", d)
			}
			if transport != server.TransportQUIC {
				if _, err := wire.ReadFrame(s, maxFrame); !errors.Is(err, io.EOF) {
					t.Errorf("after GoAway: %v, want EOF", err)
				}
			}
		})
	}
}

// STORAGE=sqlite (the default) opens goi.db in ROOT_DIR and holds the
// data-directory lock until Run has stopped (R-29, R-30, AC-17).
func TestSQLiteStoreFromRootDir(t *testing.T) {
	c := testConfig(t)
	c.Storage = config.StorageSQLite
	c.RootDir = filepath.Join(t.TempDir(), "data")
	a, err := New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.RootDir, sqlite.FileName)); err != nil {
		t.Fatalf("goi.db not created: %v", err)
	}
	// R-30: a second server on the same directory fails.
	_, err = New(c, nil, slog.New(slog.DiscardHandler))
	if !errors.Is(err, sqlite.ErrDataDirInUse) || !strings.Contains(err.Error(), "ROOT_DIR="+c.RootDir) {
		t.Fatalf("second New = %v, want ErrDataDirInUse naming ROOT_DIR", err)
	}
	// Run closes the store (and the lock) when it stops.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New after the first app stopped: %v", err)
	}
	if err := b.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// A caller-provided handler needs no store and takes no lock.
	if _, err := New(c, panicOnP{}, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("New with a handler = %v", err)
	}
}

// R-29: a goi.db the store can't use stops New with ErrIncompatibleStore.
func TestSQLiteIncompatibleStore(t *testing.T) {
	c := testConfig(t)
	c.Storage = config.StorageSQLite
	c.RootDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(c.RootDir, sqlite.FileName), []byte(strings.Repeat("not sqlite ", 50)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(c, nil, slog.New(slog.DiscardHandler))
	if !errors.Is(err, sqlite.ErrIncompatibleStore) || !strings.Contains(err.Error(), "not a goi database") {
		t.Fatalf("New = %v, want ErrIncompatibleStore", err)
	}
}

// STORAGE=memory logs that data is lost on restart and creates no files.
func TestMemoryStoreWarns(t *testing.T) {
	c := testConfig(t)
	c.RootDir = filepath.Join(t.TempDir(), "unused")
	var logs syncBuffer
	if _, err := New(c, nil, slog.New(slog.NewTextHandler(&logs, nil))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "STORAGE=memory") || !strings.Contains(logs.String(), "lost") {
		t.Errorf("logs = %q", logs.String())
	}
	if _, err := os.Stat(c.RootDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ROOT_DIR created with STORAGE=memory: %v", err)
	}
}

// fakeDrainer records Shutdown and returns err.
type fakeDrainer struct {
	err      error
	deadline time.Duration
	called   bool
}

func (d *fakeDrainer) Shutdown(ctx context.Context) error {
	d.called = true
	if dl, ok := ctx.Deadline(); ok {
		d.deadline = time.Until(dl)
	}
	return d.err
}

// R-26, F-005: shutdown drains the handler first, bounded by the drain
// timeout (capped by the stop timeout), and goes on when the drain runs
// out of time.
func TestTwoPhaseShutdown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		drainErr  error
		drain     time.Duration
		stop      time.Duration
		wantBelow time.Duration
	}{
		{"drained", nil, 8 * time.Second, 10 * time.Second, 8 * time.Second},
		{"drain timed out", context.DeadlineExceeded, 8 * time.Second, 10 * time.Second, 8 * time.Second},
		{"stop timeout caps the drain", nil, 8 * time.Second, time.Second, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			d := &fakeDrainer{err: tc.drainErr}
			served := make(chan struct{})
			l := &fakeListener{serve: func(ctx context.Context) error {
				close(served)
				<-ctx.Done()
				if !d.called {
					t.Error("listeners stopped before the drain")
				}
				return nil
			}}
			a := &App{log: slog.New(slog.NewTextHandler(logs, nil)), stopTimeout: tc.stop, drainTimeout: tc.drain,
				drainers: []Drainer{d}, ready: make(chan struct{}), listeners: []Listener{l}}
			ctx, cancel := context.WithCancel(context.Background())
			res := make(chan error, 1)
			go func() { res <- a.Run(ctx) }()
			<-served
			cancel()
			if err := <-res; err != nil {
				t.Fatalf("Run = %v", err)
			}
			if !d.called || d.deadline > tc.wantBelow || d.deadline < tc.wantBelow-time.Second {
				t.Errorf("drain called %v with %v left, want about %v", d.called, d.deadline, tc.wantBelow)
			}
			warned := strings.Contains(logs.String(), "still in flight")
			if warned != (tc.drainErr != nil) {
				t.Errorf("drain warning logged = %v:\n%s", warned, logs)
			}
		})
	}
}

// The app adopts a caller's handler as its drainer when it has Shutdown.
func TestDrainerFromHandler(t *testing.T) {
	h := &server.SessionHandler{}
	a, err := New(testConfig(t), h, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.drainers) != 1 || a.drainers[0] != h || a.broker != nil || a.drainTimeout != server.DrainTimeout {
		t.Fatalf("drainers %v, broker %v, drain timeout %v", a.drainers, a.broker, a.drainTimeout)
	}
	if a2, err := New(testConfig(t), panicOnP{}, nil); err != nil || len(a2.drainers) != 0 {
		t.Fatalf("a handler without Shutdown became a drainer: %v", err)
	}
}

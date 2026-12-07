package cmd

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
)

// fakeWire accepts one TCP connection, runs the server handshake, and
// hands each request frame to answer; a nil answer leaves the request
// unanswered. It returns the tcp:// URL.
func fakeWire(t *testing.T, answer func(req *goiv1.Frame) *goiv1.Frame) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := wire.ServerHandshake(conn, 1<<20, func(*goiv1.Hello) *goiv1.Welcome {
			return &goiv1.Welcome{IdleTimeoutMs: 60000, MaxFrameBytes: 1 << 20, MaxMessageBytes: 1 << 20}
		}); err != nil {
			t.Errorf("handshake: %v", err)
			return
		}
		for {
			f, err := wire.ReadFrame(conn, 1<<20)
			if err != nil {
				return
			}
			if f.GetRequestId() == 0 {
				continue // Ping, Cancel
			}
			if r := answer(f); r != nil {
				r.RequestId = f.GetRequestId()
				if err := wire.WriteFrame(conn, r, 1<<20); err != nil {
					return
				}
			}
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("fake server didn't finish")
		}
	})
	return "tcp://" + ln.Addr().String()
}

// F-046: fetch --ack prints the deliveries, and an ack whose attempt is no
// longer pending is a warning on stderr, not a failure.
func TestClientFetchAckNotPendingWarning(t *testing.T) {
	url := fakeWire(t, func(req *goiv1.Frame) *goiv1.Frame {
		switch {
		case req.GetFetch() != nil:
			return &goiv1.Frame{Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{Deliveries: []*goiv1.Delivery{
				{Topic: "jobs", Offset: 4, DeliveryCount: 1, Payload: []byte("a")},
				{Topic: "jobs", Offset: 5, DeliveryCount: 2, Payload: []byte("b")},
			}}}}
		case req.GetAck() != nil:
			if items := req.GetAck().GetItems(); len(items) != 2 || items[1].GetDeliveryCount() != 2 {
				t.Errorf("ack items = %v, want both attempts", items)
			}
			return &goiv1.Frame{Body: &goiv1.Frame_AckResult{AckResult: &goiv1.AckResult{Acked: []int64{4}, NotPending: []int64{5}}}}
		}
		return &goiv1.Frame{Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}}
	})
	code, out, errOut := cli(t, url, "fetch", "jobs", "w", "--max", "2", "--ack")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !strings.Contains(out, "a") || !strings.Contains(out, "b") {
		t.Errorf("stdout %q lacks the deliveries", out)
	}
	if !strings.Contains(errOut, "warning: not pending, not acked: 5") {
		t.Errorf("stderr %q, want the not-pending warning", errOut)
	}
}

// F-046: --timeout bounds connect and request, and fetch adds --wait: a
// long poll longer than --timeout still succeeds, and a server that never
// answers fails after about timeout + wait.
func TestClientFetchTimeoutAddsWait(t *testing.T) {
	urls, _ := clientServer(t, false)
	mustCLI(t, urls["tcp"], "topics", "create", "empty")
	start := time.Now()
	code, out, errOut := cli(t, urls["tcp"], "fetch", "empty", "g", "--wait", "1s", "--timeout", "300ms")
	if code != 0 || out != "" {
		t.Fatalf("fetch --wait 1s --timeout 300ms: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Errorf("returned after %s, before the 1s wait", d)
	}

	silent := fakeWire(t, func(*goiv1.Frame) *goiv1.Frame { return nil })
	start = time.Now()
	code, _, errOut = cli(t, silent, "fetch", "t", "g", "--wait", "300ms", "--timeout", "300ms")
	d := time.Since(start)
	if code == 0 || !strings.Contains(errOut, "deadline") {
		t.Errorf("unanswered fetch: exit %d, stderr %q, want a deadline failure", code, errOut)
	}
	if d < 550*time.Millisecond || d > 5*time.Second {
		t.Errorf("unanswered fetch failed after %s, want about 600ms (timeout + wait)", d)
	}
}

// F-046: nack --delay with --dead-letter dead-letters at once; the delay
// doesn't hold the message back.
func TestClientNackDelayWithDeadLetter(t *testing.T) {
	urls, _ := clientServer(t, false)
	url := urls["tcp"]
	mustCLI(t, url, "publish", "jobs", "j1")
	var fetched struct {
		Deliveries []deliveryOut `json:"deliveries"`
	}
	cliJSON(t, url, &fetched, "fetch", "jobs", "w")
	if len(fetched.Deliveries) != 1 {
		t.Fatalf("fetch = %+v", fetched)
	}
	off := strconv.FormatInt(fetched.Deliveries[0].Offset, 10)
	if out := mustCLI(t, url, "nack", "jobs", "w", off+":1", "--delay", "1h", "--dead-letter"); out != "nacked: "+off+"\n" {
		t.Errorf("nack text = %q", out)
	}
	var peeked struct {
		Messages []struct {
			Payload string            `json:"payload"`
			Headers map[string]string `json:"headers"`
		} `json:"messages"`
	}
	cliJSON(t, url, &peeked, "peek", "jobs.dlq")
	if len(peeked.Messages) != 1 || peeked.Messages[0].Payload != "j1" || peeked.Messages[0].Headers["goi-dlq-reason"] != "nack" {
		t.Errorf("dlq = %+v, want j1 dead-lettered now", peeked)
	}
	var stats map[string]any
	cliJSON(t, url, &stats, "groups", "stats", "jobs", "w")
	if b, _ := json.Marshal(stats); strings.Contains(string(b), `"pending":1`) {
		t.Errorf("group stats %s: the message is still pending", b)
	}
}

// F-062 / F-040: "goi mcp" over TLS exits 0 at end of input after the
// server went away (the connection's reader closed it first).
func TestMCPBridgeEOFAfterServerLeftTLS(t *testing.T) {
	c := config.Default(t.TempDir())
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.QUIC = false
	c.Storage = config.StorageMemory
	cert := testutil.SelfSignedCert(t)
	c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sctx, stopServer := context.WithCancel(context.Background())
	defer stopServer()
	res := make(chan error, 1)
	go func() { res <- a.Run(sctx) }()
	select {
	case <-a.Ready():
	case err := <-res:
		t.Fatalf("server didn't start: %v", err)
	}
	url := "tls://" + a.Listeners()[0].Addr().String()

	cfg := config.Default(t.TempDir())
	cfg.URL = url
	root := newRootCmd(&cfg, defaultSeams())
	var out, errOut lockedBuf
	pr, pw := io.Pipe()
	root.SetArgs([]string{"mcp", "--ca-file", cert.CertFile})
	root.SetIn(pr)
	root.SetOut(&out)
	root.SetErr(&errOut)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	go func() {
		_, _ = pw.Write([]byte(mcpInit + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_topics","arguments":{}}}` + "\n"))
	}()
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(out.String(), `"id":2,`) {
		if time.Now().After(deadline) {
			t.Fatalf("no response 2: stdout %s stderr %s", out.String(), errOut.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopServer()
	if err := <-res; err != nil {
		t.Fatalf("server Run = %v", err)
	}
	time.Sleep(300 * time.Millisecond) // the bridge's reader sees the end and closes the connection
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("goi mcp = %v after the server left, want exit 0; stderr %s", err, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("goi mcp didn't end at end of input")
	}
}

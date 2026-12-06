package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/testutil"
)

// startServer runs an in-process goi server on free ports (memory storage,
// TLS on TCP and QUIC with a test CA) and returns its URLs by transport
// ("tls", "quic") and the CA file.
func startServer(t *testing.T) (map[string]string, string) {
	t.Helper()
	cert := testutil.SelfSignedCert(t)
	c := config.Default(t.TempDir())
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.Storage = config.StorageMemory
	c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-res; err != nil {
			t.Errorf("server Run = %v", err)
		}
	})
	select {
	case <-a.Ready():
	case err := <-res:
		t.Fatalf("server didn't start: %v", err)
	}
	urls := map[string]string{}
	for _, l := range a.Listeners() {
		urls[l.Transport()] = l.Transport() + "://" + l.Addr().String()
	}
	return urls, cert.CertFile
}

func timeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// The producer publishes -n messages, each "order #i" with header seq=i,
// over every transport, and prints one line per acknowledged publish.
func TestProducerPublishes(t *testing.T) {
	urls, ca := startServer(t)
	for _, transport := range []string{"tls", "quic"} {
		t.Run(transport, func(t *testing.T) {
			ctx := timeout(t)
			topic := "orders-" + transport
			var out bytes.Buffer
			if err := run(ctx, []string{"-url", urls[transport], "-ca-file", ca, "-topic", topic, "-n", "3"}, &out); err != nil {
				t.Fatalf("run: %v\n%s", err, out.String())
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(lines) != 4 || !strings.HasPrefix(lines[0], "connected to "+urls[transport]) {
				t.Fatalf("output = %q, want a connected line and 3 published lines", out.String())
			}
			for i := 1; i <= 3; i++ {
				want := fmt.Sprintf("published %q to %s at offset %d", fmt.Sprintf("order #%d", i), topic, i)
				if lines[i] != want {
					t.Errorf("line %d = %q, want %q", i, lines[i], want)
				}
			}

			c, err := client.Dial(ctx, urls[transport], client.WithCAFile(ca))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			msgs, err := c.Peek(ctx, topic, client.PeekOptions{From: 1, Max: 10})
			if err != nil {
				t.Fatalf("Peek: %v", err)
			}
			if len(msgs) != 3 {
				t.Fatalf("topic holds %d messages, want 3", len(msgs))
			}
			for i, m := range msgs {
				seq := fmt.Sprint(i + 1)
				if string(m.Payload) != "order #"+seq || m.Headers["seq"] != seq {
					t.Errorf("message %d = %q headers %v, want %q with seq=%s", m.Offset, m.Payload, m.Headers, "order #"+seq, seq)
				}
			}
		})
	}
}

// GOI_URL is the default address when -url isn't given.
func TestProducerGOIURL(t *testing.T) {
	urls, ca := startServer(t)
	t.Setenv("GOI_URL", urls["tls"])
	var out bytes.Buffer
	if err := run(timeout(t), []string{"-ca-file", ca, "-n", "1"}, &out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), `published "order #1" to orders at offset 1`) {
		t.Errorf("output = %q", out.String())
	}
}

func TestProducerErrors(t *testing.T) {
	urls, ca := startServer(t)
	tests := []struct {
		name string
		args []string
		want string // substring of the error
	}{
		{"zero messages", []string{"-n", "0"}, "-n must be at least 1"},
		{"unknown flag", []string{"-bogus"}, "flag provided but not defined"},
		{"bad scheme", []string{"-url", "http://127.0.0.1:1"}, "connecting to http://127.0.0.1:1"},
		{"untrusted certificate", []string{"-url", urls["tls"]}, "connecting to " + urls["tls"]},
		{"invalid topic", []string{"-url", urls["tls"], "-ca-file", ca, "-topic", "bad topic"}, "publishing message 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run(timeout(t), tt.args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("run(%q) = %v, want an error containing %q", tt.args, err, tt.want)
			}
		})
	}
}

// -h is not an error for main: it prints the usage and exits 0.
func TestProducerHelp(t *testing.T) {
	if err := run(timeout(t), []string{"-h"}, &bytes.Buffer{}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("run(-h) = %v, want flag.ErrHelp", err)
	}
}

// F-071: main exits 0 for -h, 2 for a flag parse error (the flag package
// already printed it with the usage, so main doesn't print it again), and
// 1 for any other failure, which main prints; wrapping keeps the class.
func TestExitStatus(t *testing.T) {
	usage := usageError{errors.New("flag provided but not defined: -bogus")}
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 0},
		{"help", flag.ErrHelp, 0},
		{"wrapped help", fmt.Errorf("parsing: %w", flag.ErrHelp), 0},
		{"usage", usage, 2},
		{"wrapped usage", fmt.Errorf("x: %w", usage), 2},
		{"other", errors.New("connecting: refused"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exitStatus(tt.err); got != tt.want {
				t.Errorf("exitStatus(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
	if usage.Error() != "flag provided but not defined: -bogus" || errors.Unwrap(usage) == nil {
		t.Errorf("usageError = %q, unwraps to %v; want the parse error's text and cause", usage, errors.Unwrap(usage))
	}
}

// F-071: run returns a parse error as a usage error (exit 2) with the flag
// package's text; a bad flag value or a failure after parsing exits 1.
func TestRunErrorClasses(t *testing.T) {
	tests := []struct {
		args []string
		want int
	}{
		{[]string{"-bogus"}, 2},
		{[]string{"-n", "x"}, 2},
		{[]string{"-n", "0"}, 1},
		{[]string{"-url", "http://127.0.0.1:1"}, 1},
	}
	for _, tt := range tests {
		var out bytes.Buffer
		err := run(timeout(t), tt.args, &out)
		if got := exitStatus(err); got != tt.want {
			t.Errorf("run(%q) = %v, exit %d; want %d", tt.args, err, got, tt.want)
		}
	}
}

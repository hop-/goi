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
)

// startServer runs an in-process goi server on free ports (memory storage,
// plaintext TCP and QUIC with a test certificate) and returns its URLs by
// transport ("tcp", "quic"); QUIC uses the self-signed development certificate.
func startServer(t *testing.T) map[string]string {
	t.Helper()
	c := config.Default(t.TempDir())
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.Storage = config.StorageMemory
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
	return urls
}

func timeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// publish puts n messages "order #i" with header seq=i on topic, as the
// producer example does.
func publish(t *testing.T, url, topic string, n int) *client.Client {
	t.Helper()
	ctx := timeout(t, 10*time.Second)
	c, err := client.Dial(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	for i := 1; i <= n; i++ {
		msg := client.Message{Headers: map[string]string{"seq": fmt.Sprint(i)}, Payload: fmt.Appendf(nil, "order #%d", i)}
		if _, err := c.Publish(ctx, topic, msg); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// The consumer acks every delivery, nacks the first delivery of -fail's
// message so it comes back as attempt 2, stops after -n acks, and leaves
// nothing pending in its group.
func TestConsumerAcksAndRedelivers(t *testing.T) {
	urls := startServer(t)
	c := publish(t, urls["tcp"], "orders", 5)

	var out bytes.Buffer
	if err := run(timeout(t, 20*time.Second), []string{"-url", urls["tcp"], "-n", "5", "-fail", "3"}, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	want := []string{
		"connected to " + urls["tcp"],
		`offset 1 attempt 1: "order #1" processed`,
		`offset 2 attempt 1: "order #2" processed`,
		`offset 3 attempt 1: "order #3" failed, nacking`,
		`offset 3 attempt 2: "order #3" processed`,
		`offset 4 attempt 1: "order #4" processed`,
		`offset 5 attempt 1: "order #5" processed`,
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("output:\n%s\nwant %d lines", out.String(), len(want))
	}
	if !strings.HasPrefix(lines[0], want[0]) || !strings.HasSuffix(lines[0], "consuming orders as group billing") {
		t.Errorf("line 0 = %q", lines[0])
	}
	// Offset 3's redelivery may come before or after offsets 4 and 5.
	got := map[string]bool{}
	for _, l := range lines[1:] {
		got[l] = true
	}
	for _, w := range want[1:] {
		if !got[w] {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}

	st, err := c.GroupStats(timeout(t, 5*time.Second), "orders", "billing")
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 0 || st.NextOffset != 6 || st.AckFloor != 5 || st.Lag != 0 {
		t.Errorf("group stats = %+v, want nothing pending, next offset 6, ack floor 5, no lag", st)
	}
}

// Every group gets every message: a second group reads the same topic
// from the start, here over QUIC with -insecure.
func TestConsumerSecondGroupOverQUIC(t *testing.T) {
	urls := startServer(t)
	publish(t, urls["tcp"], "events", 2)

	var out bytes.Buffer
	args := []string{"-url", urls["quic"], "-insecure", "-topic", "events", "-group", "audit", "-n", "2", "-concurrency", "2"}
	if err := run(timeout(t, 20*time.Second), args, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	for _, w := range []string{"consuming events as group audit", `offset 1 attempt 1: "order #1" processed`, `offset 2 attempt 1: "order #2" processed`} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
}

// Without -n the consumer runs until its context ends, then returns nil
// promptly, even while a long poll is waiting.
func TestConsumerStopsWhenContextEnds(t *testing.T) {
	urls := startServer(t)
	c := publish(t, urls["tcp"], "idle", 0)
	if _, err := c.CreateTopic(timeout(t, 5*time.Second), "idle", client.TopicSettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := run(ctx, []string{"-url", urls["tcp"], "-topic", "idle"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run = %v, want nil when the context ends", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("run returned %v after its context ended; want well under the 5 s long poll", d)
	}
}

func TestConsumerErrors(t *testing.T) {
	urls := startServer(t)
	tests := []struct {
		name string
		args []string
		want string // substring of the error
	}{
		{"negative n", []string{"-n", "-1"}, "-n must not be negative"},
		{"unknown flag", []string{"-bogus"}, "flag provided but not defined"},
		{"bad scheme", []string{"-url", "http://127.0.0.1:1"}, "connecting to http://127.0.0.1:1"},
		{"quic without trust", []string{"-url", urls["quic"]}, "connecting to " + urls["quic"]},
		{"missing topic", []string{"-url", urls["tcp"], "-topic", "nope"}, "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run(timeout(t, 20*time.Second), tt.args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("run(%q) = %v, want an error containing %q", tt.args, err, tt.want)
			}
		})
	}
}

// -h is not an error for main: it prints the usage and exits 0.
func TestConsumerHelp(t *testing.T) {
	if err := run(timeout(t, 5*time.Second), []string{"-h"}, &bytes.Buffer{}); !errors.Is(err, flag.ErrHelp) {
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
		{[]string{"-n", "-1"}, 1},
		{[]string{"-url", "http://127.0.0.1:1"}, 1},
	}
	for _, tt := range tests {
		var out bytes.Buffer
		err := run(timeout(t, 5*time.Second), tt.args, &out)
		if got := exitStatus(err); got != tt.want {
			t.Errorf("run(%q) = %v, exit %d; want %d", tt.args, err, got, tt.want)
		}
	}
}

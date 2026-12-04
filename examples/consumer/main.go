// Command consumer reads a goi topic as a consumer group with the Go
// client's Consume loop (github.com/hop-/goi/client): each handler that
// returns nil acks its message, an error nacks it for redelivery.
//
//	go run ./examples/consumer                     # group "billing" on "orders" until Ctrl-C
//	go run ./examples/consumer -n 10               # stop after 10 messages
//	go run ./examples/consumer -fail 3             # nack message seq 3 once, see it redelivered
//	go run ./examples/consumer -url quic://127.0.0.1:4554 -insecure
//
// It needs a running server (goi, or go run . from the repository root).
// See examples/README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/hop-/goi/client"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "consumer:", err)
		stop()
		os.Exit(1)
	}
}

// run parses args, connects and consumes until ctx ends or -n messages
// were acked, printing one line per delivery to out.
func run(ctx context.Context, args []string, out io.Writer) (err error) {
	fs := flag.NewFlagSet("consumer", flag.ContinueOnError)
	url := fs.String("url", envOr("GOI_URL", "tcp://127.0.0.1:4554"), "server URL: quic://, tls:// or tcp:// (env GOI_URL)")
	caFile := fs.String("ca-file", "", "PEM CA bundle that verifies the server certificate (quic://, tls://)")
	insecure := fs.Bool("insecure", false, "skip server certificate verification (development only)")
	topic := fs.String("topic", "orders", "topic to consume")
	group := fs.String("group", "billing", "consumer group; each group gets every message once")
	n := fs.Int("n", 0, "stop after this many acked messages (0: run until interrupted)")
	concurrency := fs.Int("concurrency", 1, "handlers running at once")
	fail := fs.String("fail", "", `nack the first delivery of the message whose "seq" header has this value`)
	if err = fs.Parse(args); err != nil {
		return err
	}
	if *n < 0 {
		return errors.New("-n must not be negative")
	}

	opts := []client.Option{client.WithName("example-consumer")}
	if *caFile != "" {
		opts = append(opts, client.WithCAFile(*caFile))
	}
	if *insecure {
		opts = append(opts, client.WithInsecureSkipVerify())
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	c, err := client.Dial(dialCtx, *url, opts...)
	cancel()
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", *url, err)
	}
	defer func() {
		if cerr := c.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("closing the connection: %w", cerr)
		}
	}()
	fmt.Fprintf(out, "connected to %s (server %s); consuming %s as group %s\n", *url, c.ServerVersion(), *topic, *group)

	// Consume returns nil when its context ends, after the running
	// handlers have returned and their messages are settled.
	ctx, done := context.WithCancel(ctx)
	defer done()
	var (
		mu    sync.Mutex
		acked int
	)
	handler := func(_ context.Context, d client.Delivery) error {
		mu.Lock()
		defer mu.Unlock()
		if *fail != "" && d.Headers["seq"] == *fail && d.DeliveryCount == 1 {
			fmt.Fprintf(out, "offset %d attempt %d: %q failed, nacking\n", d.Offset, d.DeliveryCount, d.Payload)
			return errors.New("simulated failure") // nack: delivered again
		}
		acked++
		fmt.Fprintf(out, "offset %d attempt %d: %q processed\n", d.Offset, d.DeliveryCount, d.Payload)
		if *n > 0 && acked >= *n {
			done() // stop after this delivery is acked
		}
		return nil // ack
	}
	return c.Consume(ctx, *topic, *group, handler, client.ConsumeOptions{
		Concurrency: *concurrency,
		Wait:        5 * time.Second,
	})
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

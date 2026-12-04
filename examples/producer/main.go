// Command producer publishes messages to a goi topic with the Go client
// (github.com/hop-/goi/client).
//
//	go run ./examples/producer                       # 10 messages to "orders" over tcp://127.0.0.1:4554
//	go run ./examples/producer -n 100 -topic events  # 100 messages to "events"
//	go run ./examples/producer -url quic://127.0.0.1:4554 -insecure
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
	"strconv"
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
		fmt.Fprintln(os.Stderr, "producer:", err)
		stop()
		os.Exit(1)
	}
}

// run parses args, connects, publishes the messages and prints one line
// per acknowledged publish to out.
func run(ctx context.Context, args []string, out io.Writer) (err error) {
	fs := flag.NewFlagSet("producer", flag.ContinueOnError)
	url := fs.String("url", envOr("GOI_URL", "tcp://127.0.0.1:4554"), "server URL: quic://, tls:// or tcp:// (env GOI_URL)")
	caFile := fs.String("ca-file", "", "PEM CA bundle that verifies the server certificate (quic://, tls://)")
	insecure := fs.Bool("insecure", false, "skip server certificate verification (development only)")
	topic := fs.String("topic", "orders", "topic to publish to (auto-created by default)")
	n := fs.Int("n", 10, "number of messages to publish")
	if err = fs.Parse(args); err != nil {
		return err
	}
	if *n < 1 {
		return errors.New("-n must be at least 1")
	}

	var opts []client.Option
	opts = append(opts, client.WithName("example-producer"))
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
	// Close waits for answers still in flight, then closes the connection.
	defer func() {
		if cerr := c.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("closing the connection: %w", cerr)
		}
	}()
	fmt.Fprintf(out, "connected to %s (server %s)\n", *url, c.ServerVersion())

	for i := 1; i <= *n; i++ {
		msg := client.Message{
			Headers: map[string]string{"seq": strconv.Itoa(i)},
			Payload: fmt.Appendf(nil, "order #%d", i),
		}
		// Publish returns once the server has stored the message (R-12).
		offsets, err := c.Publish(ctx, *topic, msg)
		if err != nil {
			return fmt.Errorf("publishing message %d: %w", i, err)
		}
		fmt.Fprintf(out, "published %q to %s at offset %d\n", msg.Payload, *topic, offsets[0])
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

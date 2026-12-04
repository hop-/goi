package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/config"
	"github.com/spf13/cobra"
)

// defaultClientTimeout bounds a client command (dial and request); a
// fetch's --wait is added to it.
const defaultClientTimeout = 10 * time.Second

// clientFlags are the persistent flags of "goi client".
type clientFlags struct {
	cfg     *config.Config // URL, CAFile, Insecure
	timeout time.Duration
}

const clientLong = `Talk to a running goi server over the wire protocol, with the Go client
library (github.com/hop-/goi/client): publish, fetch and settle messages,
peek, and inspect or administer topics and consumer groups.

The server address is --url, else the environment variable GOI_URL, else
quic://127.0.0.1:4554. Schemes: quic:// (QUIC, always TLS), tls:// (TCP
with TLS) and tcp:// (plaintext TCP). There is no fallback between them.
TLS verifies the server certificate against the system roots; a server
with a self-signed certificate (the default for QUIC without TLS_CERT)
needs --ca-file (GOI_CA_FILE) or, for local development only, --insecure
(GOI_INSECURE).

Delivery is at-least-once. "fetch" delivers messages to a consumer group
and prints each one's offset and attempt (delivery_count); settle each one
before its deadline with "ack", "nack" or "extend", passing OFFSET:ATTEMPT
so a late ack of an attempt that was already redelivered is reported as
not pending instead of acking the newer attempt. A bare OFFSET settles
whatever attempt is pending.

Payloads print as text when they are valid UTF-8, else as base64 (marked
"(base64)" in text output, "encoding":"base64" in JSON). Commands with
--format json print one JSON document with stable snake_case fields for
scripts. Errors print "Error: [code] message" on stderr and exit 1.`

func newClientCmd(cfg *config.Config) *cobra.Command {
	f := &clientFlags{cfg: cfg}
	c := &cobra.Command{
		Use:   "client",
		Short: "Publish, fetch and administer a running goi server from the shell",
		Long:  clientLong,
		Example: `  goi client publish orders '{"id":1}'
  echo hello | goi client publish orders - --header source=cli
  goi client fetch orders billing --max 10 --wait 5s
  goi client ack orders billing 1:1 2:1
  goi client topics stats orders --format json
  goi client --url tcp://127.0.0.1:4554 topics list
  GOI_URL=quic://mq.example.com:4554 GOI_CA_FILE=ca.pem goi client topics`,
		Args: cobra.NoArgs,
		RunE: showHelp,
	}
	config.RegisterFlags(c.PersistentFlags(), cfg, config.ScopeClient)
	c.PersistentFlags().DurationVar(&f.timeout, "timeout", defaultClientTimeout, "bound on the whole command (connect and request; fetch adds --wait)")
	c.AddCommand(
		newClientPublishCmd(f),
		newClientFetchCmd(f),
		newClientSettleCmd(f, "ack"),
		newClientSettleCmd(f, "nack"),
		newClientSettleCmd(f, "extend"),
		newClientPeekCmd(f),
		newClientTopicsCmd(f),
		newClientGroupsCmd(f),
		newClientReplayCmd(f),
	)
	return c
}

// showHelp is the RunE of a command group: it prints the group's help.
func showHelp(cmd *cobra.Command, _ []string) error { return cmd.Help() }

// run dials the server, runs fn within the timeout (plus extra), and
// closes the connection.
func (f *clientFlags) run(cmd *cobra.Command, extra time.Duration, fn func(ctx context.Context, c *client.Client) error) (err error) {
	if f.timeout <= 0 {
		return fmt.Errorf("invalid --timeout %s: must be positive", f.timeout)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), f.timeout+extra)
	defer cancel()
	c, err := client.Dial(ctx, f.cfg.URL, clientOptions(f.cfg)...)
	if err != nil {
		return dialHint(err)
	}
	defer func() {
		if cerr := c.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing the connection: %w", cerr)
		}
	}()
	return fn(ctx, c)
}

// clientOptions returns the dial options of the client settings in cfg
// (--ca-file, --insecure).
func clientOptions(cfg *config.Config) []client.Option {
	var opts []client.Option
	if cfg.CAFile != "" {
		opts = append(opts, client.WithCAFile(cfg.CAFile))
	}
	if cfg.Insecure {
		opts = append(opts, client.WithInsecureSkipVerify())
	}
	return opts
}

// dialHint adds a hint to a certificate verification failure.
func dialHint(err error) error {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	if errors.As(err, &cv) || errors.As(err, &ua) {
		return fmt.Errorf("%w; hint: pass the server's CA with --ca-file (GOI_CA_FILE), or --insecure for local development", err)
	}
	return err
}

// checkFormat validates a --format value.
func checkFormat(format string) error {
	if format != "text" && format != "json" {
		return fmt.Errorf("invalid --format %q: use text or json", format)
	}
	return nil
}

func addFormatFlag(c *cobra.Command, format *string) {
	c.Flags().StringVarP(format, "format", "f", "text", "output format: text or json")
}

func newClientPublishCmd(f *clientFlags) *cobra.Command {
	var (
		headers []string
		format  string
	)
	c := &cobra.Command{
		Use:   "publish TOPIC [DATA | -]",
		Short: "Publish one message",
		Long: `Publish one message to TOPIC and print its offset. The payload is DATA,
or stdin when DATA is "-" or omitted. --header k=v adds a header and may
be repeated. The topic is created on first use when the server allows it
(AUTO_CREATE_TOPICS).`,
		Example: `  goi client publish orders '{"id":1}'
  goi client publish orders --header source=cli --header kind=test 'hello'
  cat event.json | goi client publish orders -
  goi client publish orders hi --format json   # {"offsets":[0]}`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			hs, err := parseHeaders(headers)
			if err != nil {
				return err
			}
			var payload []byte
			if len(args) == 2 && args[1] != "-" {
				payload = []byte(args[1])
			} else {
				if payload, err = io.ReadAll(cmd.InOrStdin()); err != nil {
					return fmt.Errorf("reading the payload from stdin: %w", err)
				}
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				offs, err := c.Publish(ctx, args[0], client.Message{Headers: hs, Payload: payload})
				if err != nil {
					return err
				}
				return printOffsets(cmd.OutOrStdout(), format, offs)
			})
		},
	}
	c.Flags().StringArrayVarP(&headers, "header", "H", nil, "header as key=value (repeatable)")
	addFormatFlag(c, &format)
	return c
}

// parseHeaders parses k=v flags.
func parseHeaders(kvs []string) (map[string]string, error) {
	if len(kvs) == 0 {
		return nil, nil
	}
	hs := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --header %q: use key=value", kv)
		}
		hs[k] = v
	}
	return hs, nil
}

func newClientFetchCmd(f *clientFlags) *cobra.Command {
	var (
		maxN   int
		wait   time.Duration
		ack    bool
		start  string
		format string
	)
	c := &cobra.Command{
		Use:   "fetch TOPIC GROUP",
		Short: "Fetch messages for a consumer group",
		Long: `Deliver up to --max messages of TOPIC to consumer GROUP (created on first
use, at --start) and print them. With --wait, wait up to that long (at
most 30s) for a first message when none is available. Each delivery must
be settled before its deadline: --ack acks every printed delivery after
printing; otherwise use "goi client ack|nack|extend TOPIC GROUP
OFFSET:ATTEMPT". An empty result prints nothing (text) or
{"deliveries":[]} (json).`,
		Example: `  goi client fetch orders billing
  goi client fetch orders billing --max 10 --wait 5s
  goi client fetch orders billing --ack --format json
  goi client fetch orders audit --start latest --wait 30s`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			var st client.Start
			switch start {
			case "earliest":
				st = client.StartEarliest
			case "latest":
				st = client.StartLatest
			default:
				return fmt.Errorf("invalid --start %q: use earliest or latest", start)
			}
			cmd.SilenceUsage = true
			return f.run(cmd, wait, func(ctx context.Context, c *client.Client) error {
				ds, err := c.Fetch(ctx, args[0], args[1], client.FetchOptions{Max: maxN, Wait: wait, Start: st})
				if err != nil {
					return err
				}
				if err := printDeliveries(cmd.OutOrStdout(), format, ds); err != nil {
					return err
				}
				if !ack || len(ds) == 0 {
					return nil
				}
				items := make([]client.AckItem, len(ds))
				for i, d := range ds {
					items[i] = client.AckItem{Offset: d.Offset, DeliveryCount: d.DeliveryCount}
				}
				r, err := c.Ack(ctx, args[0], args[1], items)
				if err != nil {
					return fmt.Errorf("fetched, but the ack failed (the messages will be delivered again): %w", err)
				}
				if len(r.NotPending) > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: not pending, not acked: %s\n", joinOffsets(r.NotPending))
				}
				return nil
			})
		},
	}
	c.Flags().IntVarP(&maxN, "max", "n", 1, "most messages to deliver (1-1000)")
	c.Flags().DurationVarP(&wait, "wait", "w", 0, "wait up to this long for a first message (max 30s)")
	c.Flags().BoolVar(&ack, "ack", false, "ack every delivery after printing it")
	c.Flags().StringVar(&start, "start", "earliest", "where a new group starts: earliest or latest")
	addFormatFlag(c, &format)
	return c
}

// parseAckItems parses OFFSET[:DELIVERY_COUNT] arguments.
func parseAckItems(args []string) ([]client.AckItem, error) {
	items := make([]client.AckItem, len(args))
	for i, a := range args {
		off, cnt, hasCount := strings.Cut(a, ":")
		o, err := strconv.ParseInt(off, 10, 64)
		if err != nil || o < 0 {
			return nil, fmt.Errorf("invalid offset %q: use OFFSET or OFFSET:ATTEMPT with whole numbers", a)
		}
		items[i].Offset = o
		if hasCount {
			n, err := strconv.ParseUint(cnt, 10, 31)
			if err != nil {
				return nil, fmt.Errorf("invalid attempt in %q: use OFFSET:ATTEMPT with whole numbers", a)
			}
			items[i].DeliveryCount = int(n)
		}
	}
	return items, nil
}

func newClientSettleCmd(f *clientFlags, op string) *cobra.Command {
	var (
		delay      time.Duration
		deadLetter bool
		format     string
	)
	short := map[string]string{
		"ack":    "Acknowledge deliveries",
		"nack":   "Give deliveries back for redelivery, or dead-letter them",
		"extend": "Restart the ack deadline of deliveries",
	}[op]
	long := map[string]string{
		"ack": `Acknowledge deliveries of GROUP on TOPIC, so they are not delivered again.
Each argument is OFFSET:ATTEMPT (the delivery_count fetch printed) or a
bare OFFSET (any attempt). Offsets whose attempt is no longer pending
(already acked, expired and redelivered, or dead-lettered) are listed as
not pending; that is not an error.`,
		"nack": `Give deliveries of GROUP on TOPIC back, to be delivered again after
--delay, or move them to TOPIC.dlq at once with --dead-letter. Arguments
are OFFSET:ATTEMPT or a bare OFFSET (any attempt). Offsets no longer
pending are listed as not pending.`,
		"extend": `Restart the ack deadline of deliveries of GROUP on TOPIC (the topic's ack
wait from now), for work that takes longer. Arguments are OFFSET:ATTEMPT
or a bare OFFSET (any attempt). Offsets no longer pending are listed as
not pending.`,
	}[op]
	example := map[string]string{
		"ack": `  goi client ack orders billing 1:1
  goi client ack orders billing 3:2 4:1 5
  goi client ack orders billing 7 --format json   # {"acked":[7],"not_pending":[]}`,
		"nack": `  goi client nack orders billing 3:1
  goi client nack orders billing 3:1 --delay 30s
  goi client nack orders billing 3:2 --dead-letter`,
		"extend": `  goi client extend orders billing 3:1
  goi client extend orders billing 3:1 4:1 --format json`,
	}[op]
	c := &cobra.Command{
		Use:     op + " TOPIC GROUP OFFSET[:ATTEMPT]...",
		Short:   short,
		Long:    long,
		Example: example,
		Args:    cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			items, err := parseAckItems(args[2:])
			if err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				var done, notPending []int64
				switch op {
				case "ack":
					r, err := c.Ack(ctx, args[0], args[1], items)
					if err != nil {
						return err
					}
					done, notPending = r.Acked, r.NotPending
				case "nack":
					r, err := c.Nack(ctx, args[0], args[1], items, client.NackOptions{Delay: delay, DeadLetter: deadLetter})
					if err != nil {
						return err
					}
					done, notPending = r.Nacked, r.NotPending
				default:
					r, err := c.Extend(ctx, args[0], args[1], items)
					if err != nil {
						return err
					}
					done, notPending = r.Extended, r.NotPending
				}
				return printSettled(cmd.OutOrStdout(), format, op, done, notPending)
			})
		},
	}
	if op == "nack" {
		c.Flags().DurationVar(&delay, "delay", 0, "redeliver after this long")
		c.Flags().BoolVar(&deadLetter, "dead-letter", false, "move the messages to TOPIC.dlq now")
	}
	addFormatFlag(c, &format)
	return c
}

func newClientPeekCmd(f *clientFlags) *cobra.Command {
	var (
		from   int64
		maxN   int
		format string
	)
	c := &cobra.Command{
		Use:   "peek TOPIC",
		Short: "Read messages without consuming them",
		Long: `Print up to --max messages of TOPIC from offset --from (0: the earliest)
without touching any consumer group.`,
		Example: `  goi client peek orders
  goi client peek orders --from 100 --max 5
  goi client peek orders.dlq --format json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				ms, err := c.Peek(ctx, args[0], client.PeekOptions{From: from, Max: maxN})
				if err != nil {
					return err
				}
				return printMessages(cmd.OutOrStdout(), format, ms)
			})
		},
	}
	c.Flags().Int64Var(&from, "from", 0, "first offset to read (0: the earliest)")
	c.Flags().IntVarP(&maxN, "max", "n", 10, "most messages to print (1-1000)")
	addFormatFlag(c, &format)
	return c
}

// topicSettingsFlags are the settings flags of topics create and update.
type topicSettingsFlags struct {
	maxAge      time.Duration
	maxMessages int64
	ackWait     time.Duration
	maxDeliver  int
}

func (s *topicSettingsFlags) register(c *cobra.Command) {
	c.Flags().DurationVar(&s.maxAge, "max-age", 0, "delete messages older than this (0: keep forever)")
	c.Flags().Int64Var(&s.maxMessages, "max-messages", 0, "keep at most this many messages (0: no cap)")
	c.Flags().DurationVar(&s.ackWait, "ack-wait", 0, "how long a delivery stays pending before redelivery (1s-12h)")
	c.Flags().IntVar(&s.maxDeliver, "max-deliver", 0, "attempts before dead-lettering (0: unlimited)")
}

// update returns the settings whose flags were given.
func (s *topicSettingsFlags) update(c *cobra.Command) client.TopicSettingsUpdate {
	var u client.TopicSettingsUpdate
	if c.Flags().Changed("max-age") {
		u.MaxAge = &s.maxAge
	}
	if c.Flags().Changed("max-messages") {
		u.MaxMessages = &s.maxMessages
	}
	if c.Flags().Changed("ack-wait") {
		u.AckWait = &s.ackWait
	}
	if c.Flags().Changed("max-deliver") {
		u.MaxDeliver = &s.maxDeliver
	}
	return u
}

func newClientTopicsCmd(f *clientFlags) *cobra.Command {
	var format string
	list := func(cmd *cobra.Command, _ []string) error {
		if err := checkFormat(format); err != nil {
			return err
		}
		cmd.SilenceUsage = true
		return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
			ts, err := c.ListTopics(ctx)
			if err != nil {
				return err
			}
			return printTopics(cmd.OutOrStdout(), format, ts)
		})
	}
	topics := &cobra.Command{
		Use:   "topics",
		Short: "List, inspect and administer topics",
		Long: `Without a subcommand, list the topics (the same as "topics list").
Admin subcommands (create, update, delete, purge) are always available on
the wire protocol.`,
		Example: `  goi client topics
  goi client topics stats orders
  goi client topics create orders --ack-wait 1m --max-deliver 3
  goi client topics update orders --max-age 72h
  goi client topics purge orders`,
		Args: cobra.NoArgs,
		RunE: list,
	}
	addFormatFlag(topics, &format)

	var listFormat string
	listCmd := &cobra.Command{
		Use:     "list",
		Short:   "List the topics",
		Long:    `List every topic, dead-letter topics included, with its settings.`,
		Example: "  goi client topics list\n  goi client topics list --format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			format = listFormat
			return list(cmd, args)
		},
	}
	addFormatFlag(listCmd, &listFormat)

	var statsFormat string
	statsCmd := &cobra.Command{
		Use:     "stats TOPIC",
		Short:   "Show a topic's settings and counts",
		Long:    `Show a topic's settings, offsets, message count, bytes and groups.`,
		Example: "  goi client topics stats orders\n  goi client topics stats orders --format json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(statsFormat); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				st, err := c.TopicStats(ctx, args[0])
				if err != nil {
					return err
				}
				return printTopicStats(cmd.OutOrStdout(), statsFormat, st)
			})
		},
	}
	addFormatFlag(statsCmd, &statsFormat)

	topics.AddCommand(listCmd, statsCmd,
		newTopicWriteCmd(f, "create"), newTopicWriteCmd(f, "update"),
		newTopicDropCmd(f, "delete"), newTopicDropCmd(f, "purge"))
	return topics
}

func newTopicWriteCmd(f *clientFlags, op string) *cobra.Command {
	var (
		s      topicSettingsFlags
		format string
	)
	long := map[string]string{
		"create": `Create TOPIC. Settings not given take the server defaults
(DEFAULT_MAX_AGE, DEFAULT_ACK_WAIT, DEFAULT_MAX_DELIVER). Fails with
already_exists when it exists.`,
		"update": `Change the given settings of TOPIC; the others keep their values.`,
	}[op]
	c := &cobra.Command{
		Use:   op + " TOPIC",
		Short: map[string]string{"create": "Create a topic", "update": "Change a topic's settings"}[op],
		Long:  long,
		Example: map[string]string{
			"create": "  goi client topics create orders\n  goi client topics create orders --ack-wait 1m --max-deliver 3 --max-age 168h",
			"update": "  goi client topics update orders --max-age 72h\n  goi client topics update orders --max-deliver 0 --format json",
		}[op],
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			u := s.update(cmd)
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				var info client.TopicInfo
				var err error
				if op == "create" {
					info, err = c.CreateTopic(ctx, args[0], u)
				} else {
					info, err = c.UpdateTopic(ctx, args[0], u)
				}
				if err != nil {
					return err
				}
				return printTopic(cmd.OutOrStdout(), format, info)
			})
		},
	}
	s.register(c)
	addFormatFlag(c, &format)
	return c
}

func newTopicDropCmd(f *clientFlags, op string) *cobra.Command {
	long := map[string]string{
		"delete": `Delete TOPIC with its messages, consumer groups and pending state. Its
dead-letter topic (TOPIC.dlq) is kept.`,
		"purge": `Delete every message of TOPIC and move every consumer group to the
topic's next offset with nothing in flight. The topic and its settings
stay.`,
	}[op]
	return &cobra.Command{
		Use:     op + " TOPIC",
		Short:   map[string]string{"delete": "Delete a topic", "purge": "Delete every message of a topic"}[op],
		Long:    long,
		Example: "  goi client topics " + op + " orders",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				var err error
				if op == "delete" {
					err = c.DeleteTopic(ctx, args[0])
				} else {
					err = c.PurgeTopic(ctx, args[0])
				}
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%sd topic %s\n", op, args[0])
				return err
			})
		},
	}
}

func newClientGroupsCmd(f *clientFlags) *cobra.Command {
	groups := &cobra.Command{
		Use:   "groups",
		Short: "List, inspect and administer consumer groups",
		Long: `Inspect and administer the consumer groups of a topic. A group is created
by its first fetch (or by reset).`,
		Example: `  goi client groups list orders
  goi client groups stats orders billing
  goi client groups reset orders billing --to earliest
  goi client groups reset orders billing --to 2026-12-01T00:00:00Z
  goi client groups delete orders billing`,
		Args: cobra.NoArgs,
		RunE: showHelp,
	}

	var listFormat string
	listCmd := &cobra.Command{
		Use:     "list TOPIC",
		Short:   "List a topic's consumer groups",
		Long:    `List the consumer groups of TOPIC with their next offsets.`,
		Example: "  goi client groups list orders\n  goi client groups list orders --format json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(listFormat); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				gs, err := c.ListGroups(ctx, args[0])
				if err != nil {
					return err
				}
				return printGroups(cmd.OutOrStdout(), listFormat, gs)
			})
		},
	}
	addFormatFlag(listCmd, &listFormat)

	var statsFormat string
	statsCmd := &cobra.Command{
		Use:     "stats TOPIC GROUP",
		Short:   "Show a consumer group's counts",
		Long:    `Show a consumer group's next offset, ack floor, pending, expired and lag.`,
		Example: "  goi client groups stats orders billing\n  goi client groups stats orders billing --format json",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(statsFormat); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				st, err := c.GroupStats(ctx, args[0], args[1])
				if err != nil {
					return err
				}
				return printGroupStats(cmd.OutOrStdout(), statsFormat, st)
			})
		},
	}
	addFormatFlag(statsCmd, &statsFormat)

	var (
		to          string
		resetFormat string
	)
	resetCmd := &cobra.Command{
		Use:   "reset TOPIC GROUP --to earliest|latest|OFFSET|TIME",
		Short: "Move a consumer group",
		Long: `Move GROUP of TOPIC to the earliest message, the next message (latest), an
offset, or the first message published at or after an RFC 3339 time, and
clear its in-flight deliveries. Creates the group when missing.`,
		Example: `  goi client groups reset orders billing --to earliest
  goi client groups reset orders billing --to latest
  goi client groups reset orders billing --to 1200
  goi client groups reset orders billing --to 2026-12-01T00:00:00Z`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(resetFormat); err != nil {
				return err
			}
			target, err := parseResetTarget(to)
			if err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				g, err := c.ResetGroup(ctx, args[0], args[1], target)
				if err != nil {
					return err
				}
				return printGroup(cmd.OutOrStdout(), resetFormat, g)
			})
		},
	}
	resetCmd.Flags().StringVar(&to, "to", "", "earliest, latest, an offset, or an RFC 3339 time (required)")
	addFormatFlag(resetCmd, &resetFormat)

	deleteCmd := &cobra.Command{
		Use:     "delete TOPIC GROUP",
		Short:   "Delete a consumer group",
		Long:    `Delete GROUP of TOPIC with its cursor and pending state.`,
		Example: "  goi client groups delete orders billing",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				if err := c.DeleteGroup(ctx, args[0], args[1]); err != nil {
					return err
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "deleted group %s of topic %s\n", args[1], args[0])
				return err
			})
		},
	}

	groups.AddCommand(listCmd, statsCmd, resetCmd, deleteCmd)
	return groups
}

// parseResetTarget parses --to.
func parseResetTarget(to string) (client.ResetTarget, error) {
	switch to {
	case "":
		return client.ResetTarget{}, errors.New("--to is required: earliest, latest, an offset, or an RFC 3339 time")
	case "earliest":
		return client.ResetTarget{Kind: client.ResetEarliest}, nil
	case "latest":
		return client.ResetTarget{Kind: client.ResetLatest}, nil
	}
	if off, err := strconv.ParseInt(to, 10, 64); err == nil && off >= 0 {
		return client.ResetTarget{Kind: client.ResetOffset, Offset: off}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, to); err == nil {
		return client.ResetTarget{Kind: client.ResetTime, Time: t}, nil
	}
	return client.ResetTarget{}, fmt.Errorf("invalid --to %q: use earliest, latest, an offset, or an RFC 3339 time", to)
}

func newClientReplayCmd(f *clientFlags) *cobra.Command {
	var (
		maxN   int
		format string
	)
	c := &cobra.Command{
		Use:   "replay-dlq TOPIC",
		Short: "Move dead-lettered messages back to their topic",
		Long: `Move up to --max of the oldest messages of TOPIC.dlq back to TOPIC as new
messages, with their original headers (goi-dlq-* dropped, goi-replayed-from
added), and print how many moved.`,
		Example: `  goi client replay-dlq orders
  goi client replay-dlq orders --max 10 --format json   # {"count":10}`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return f.run(cmd, 0, func(ctx context.Context, c *client.Client) error {
				n, err := c.ReplayDLQ(ctx, args[0], maxN)
				if err != nil {
					return err
				}
				if format == "json" {
					return writeJSON(cmd.OutOrStdout(), struct {
						Count int `json:"count"`
					}{n})
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "replayed %d messages from %s.dlq to %s\n", n, args[0], args[0])
				return err
			})
		},
	}
	c.Flags().IntVarP(&maxN, "max", "n", 0, "most messages to move (0: up to 1000)")
	addFormatFlag(c, &format)
	return c
}

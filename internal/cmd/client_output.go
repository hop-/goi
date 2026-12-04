package cmd

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/hop-/goi/client"
)

// Payload encodings in output (the MCP rule R-32, so the CLI and MCP print
// messages the same way).
const (
	encodingText   = "text"
	encodingBase64 = "base64"
)

// encodePayload returns b as text when it is valid UTF-8, else as base64,
// with the encoding used.
func encodePayload(b []byte) (string, string) {
	if utf8.Valid(b) {
		return string(b), encodingText
	}
	return base64.StdEncoding.EncodeToString(b), encodingBase64
}

// timeJSON formats a time for JSON output: RFC 3339 in UTC with
// milliseconds, or "" for the zero time.
func timeJSON(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// nonNil keeps empty lists as [] in JSON.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func headersOrEmpty(h map[string]string) map[string]string {
	if h == nil {
		return map[string]string{}
	}
	return h
}

func joinOffsets(offs []int64) string {
	s := make([]string, len(offs))
	for i, o := range offs {
		s[i] = strconv.FormatInt(o, 10)
	}
	return strings.Join(s, " ")
}

func printOffsets(w io.Writer, format string, offs []int64) error {
	if format == "json" {
		return writeJSON(w, struct {
			Offsets []int64 `json:"offsets"`
		}{nonNil(offs)})
	}
	_, err := fmt.Fprintln(w, joinOffsets(offs))
	return err
}

// deliveryJSON is a delivery in JSON output.
type deliveryJSON struct {
	Topic         string            `json:"topic"`
	Offset        int64             `json:"offset"`
	DeliveryCount int               `json:"delivery_count"`
	PublishedAt   string            `json:"published_at"`
	AckDeadline   string            `json:"ack_deadline"`
	Headers       map[string]string `json:"headers"`
	Payload       string            `json:"payload"`
	Encoding      string            `json:"encoding"`
}

// messageJSON is a stored message in JSON output.
type messageJSON struct {
	Offset      int64             `json:"offset"`
	PublishedAt string            `json:"published_at"`
	Headers     map[string]string `json:"headers"`
	Payload     string            `json:"payload"`
	Encoding    string            `json:"encoding"`
}

func printDeliveries(w io.Writer, format string, ds []client.Delivery) error {
	if format == "json" {
		out := make([]deliveryJSON, len(ds))
		for i, d := range ds {
			p, enc := encodePayload(d.Payload)
			out[i] = deliveryJSON{
				Topic: d.Topic, Offset: d.Offset, DeliveryCount: d.DeliveryCount,
				PublishedAt: timeJSON(d.PublishedAt), AckDeadline: timeJSON(d.AckDeadline),
				Headers: headersOrEmpty(d.Headers), Payload: p, Encoding: enc,
			}
		}
		return writeJSON(w, struct {
			Deliveries []deliveryJSON `json:"deliveries"`
		}{out})
	}
	for _, d := range ds {
		if _, err := fmt.Fprintf(w, "offset %d  attempt %d  published %s  ack by %s  (settle as %d:%d)\n",
			d.Offset, d.DeliveryCount, timeJSON(d.PublishedAt), timeJSON(d.AckDeadline), d.Offset, d.DeliveryCount); err != nil {
			return err
		}
		if err := printBody(w, d.Headers, d.Payload); err != nil {
			return err
		}
	}
	return nil
}

func printMessages(w io.Writer, format string, ms []client.StoredMessage) error {
	if format == "json" {
		out := make([]messageJSON, len(ms))
		for i, m := range ms {
			p, enc := encodePayload(m.Payload)
			out[i] = messageJSON{Offset: m.Offset, PublishedAt: timeJSON(m.PublishedAt), Headers: headersOrEmpty(m.Headers), Payload: p, Encoding: enc}
		}
		return writeJSON(w, struct {
			Messages []messageJSON `json:"messages"`
		}{out})
	}
	for _, m := range ms {
		if _, err := fmt.Fprintf(w, "offset %d  published %s\n", m.Offset, timeJSON(m.PublishedAt)); err != nil {
			return err
		}
		if err := printBody(w, m.Headers, m.Payload); err != nil {
			return err
		}
	}
	return nil
}

// printBody prints a message's headers (sorted) and payload, indented.
func printBody(w io.Writer, headers map[string]string, payload []byte) error {
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		if _, err := fmt.Fprintf(w, "  header %s=%s\n", k, headers[k]); err != nil {
			return err
		}
	}
	p, enc := encodePayload(payload)
	label := "payload"
	if enc == encodingBase64 {
		label = "payload (base64)"
	}
	_, err := fmt.Fprintf(w, "  %s %s\n", label, p)
	return err
}

func printSettled(w io.Writer, format, op string, done, notPending []int64) error {
	past := map[string]string{"ack": "acked", "nack": "nacked", "extend": "extended"}[op]
	if format == "json" {
		return writeJSON(w, map[string][]int64{past: nonNil(done), "not_pending": nonNil(notPending)})
	}
	if _, err := fmt.Fprintf(w, "%s: %s\n", past, joinOffsets(done)); err != nil {
		return err
	}
	if len(notPending) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "not pending: %s\n", joinOffsets(notPending))
	return err
}

// settingsJSON is a topic's settings in JSON output; durations are Go
// duration strings.
type settingsJSON struct {
	MaxAge      string `json:"max_age"`
	MaxMessages int64  `json:"max_messages"`
	AckWait     string `json:"ack_wait"`
	MaxDeliver  int    `json:"max_deliver"`
}

type topicJSON struct {
	Name      string       `json:"name"`
	CreatedAt string       `json:"created_at"`
	Settings  settingsJSON `json:"settings"`
}

func toTopicJSON(t client.TopicInfo) topicJSON {
	return topicJSON{
		Name:      t.Name,
		CreatedAt: timeJSON(t.CreatedAt),
		Settings: settingsJSON{
			MaxAge:      t.Settings.MaxAge.String(),
			MaxMessages: t.Settings.MaxMessages,
			AckWait:     t.Settings.AckWait.String(),
			MaxDeliver:  t.Settings.MaxDeliver,
		},
	}
}

func printTopics(w io.Writer, format string, ts []client.TopicInfo) error {
	if format == "json" {
		out := make([]topicJSON, len(ts))
		for i, t := range ts {
			out[i] = toTopicJSON(t)
		}
		return writeJSON(w, struct {
			Topics []topicJSON `json:"topics"`
		}{out})
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMAX_AGE\tMAX_MESSAGES\tACK_WAIT\tMAX_DELIVER\tCREATED")
	for _, t := range ts {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%d\t%s\n", t.Name, t.Settings.MaxAge, t.Settings.MaxMessages,
			t.Settings.AckWait, t.Settings.MaxDeliver, timeJSON(t.CreatedAt))
	}
	return tw.Flush()
}

func printTopic(w io.Writer, format string, t client.TopicInfo) error {
	if format == "json" {
		return writeJSON(w, toTopicJSON(t))
	}
	return printFields(w, topicFields(t))
}

func topicFields(t client.TopicInfo) [][2]string {
	return [][2]string{
		{"name", t.Name},
		{"created_at", timeJSON(t.CreatedAt)},
		{"max_age", t.Settings.MaxAge.String()},
		{"max_messages", strconv.FormatInt(t.Settings.MaxMessages, 10)},
		{"ack_wait", t.Settings.AckWait.String()},
		{"max_deliver", strconv.Itoa(t.Settings.MaxDeliver)},
	}
}

// printFields prints aligned "key: value" lines.
func printFields(w io.Writer, fields [][2]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 1, ' ', 0)
	for _, f := range fields {
		fmt.Fprintf(tw, "%s:\t%s\n", f[0], f[1])
	}
	return tw.Flush()
}

func printTopicStats(w io.Writer, format string, st client.TopicStats) error {
	if format == "json" {
		return writeJSON(w, struct {
			topicJSON
			FirstOffset int64    `json:"first_offset"`
			NextOffset  int64    `json:"next_offset"`
			Count       int64    `json:"count"`
			Bytes       int64    `json:"bytes"`
			Groups      []string `json:"groups"`
		}{toTopicJSON(st.TopicInfo), st.FirstOffset, st.NextOffset, st.Count, st.Bytes, nonNil(st.Groups)})
	}
	return printFields(w, append(topicFields(st.TopicInfo), [][2]string{
		{"first_offset", strconv.FormatInt(st.FirstOffset, 10)},
		{"next_offset", strconv.FormatInt(st.NextOffset, 10)},
		{"count", strconv.FormatInt(st.Count, 10)},
		{"bytes", strconv.FormatInt(st.Bytes, 10)},
		{"groups", strings.Join(st.Groups, " ")},
	}...))
}

type groupJSON struct {
	Topic      string `json:"topic"`
	Name       string `json:"name"`
	CreatedAt  string `json:"created_at"`
	NextOffset int64  `json:"next_offset"`
}

func toGroupJSON(g client.GroupInfo) groupJSON {
	return groupJSON{Topic: g.Topic, Name: g.Name, CreatedAt: timeJSON(g.CreatedAt), NextOffset: g.NextOffset}
}

func groupFields(g client.GroupInfo) [][2]string {
	return [][2]string{
		{"topic", g.Topic},
		{"name", g.Name},
		{"created_at", timeJSON(g.CreatedAt)},
		{"next_offset", strconv.FormatInt(g.NextOffset, 10)},
	}
}

func printGroups(w io.Writer, format string, gs []client.GroupInfo) error {
	if format == "json" {
		out := make([]groupJSON, len(gs))
		for i, g := range gs {
			out[i] = toGroupJSON(g)
		}
		return writeJSON(w, struct {
			Groups []groupJSON `json:"groups"`
		}{out})
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tNEXT_OFFSET\tCREATED")
	for _, g := range gs {
		fmt.Fprintf(tw, "%s\t%d\t%s\n", g.Name, g.NextOffset, timeJSON(g.CreatedAt))
	}
	return tw.Flush()
}

func printGroup(w io.Writer, format string, g client.GroupInfo) error {
	if format == "json" {
		return writeJSON(w, toGroupJSON(g))
	}
	return printFields(w, groupFields(g))
}

func printGroupStats(w io.Writer, format string, st client.GroupStats) error {
	if format == "json" {
		return writeJSON(w, struct {
			groupJSON
			AckFloor int64 `json:"ack_floor"`
			Pending  int64 `json:"pending"`
			Expired  int64 `json:"expired"`
			Lag      int64 `json:"lag"`
		}{toGroupJSON(st.GroupInfo), st.AckFloor, st.Pending, st.Expired, st.Lag})
	}
	return printFields(w, append(groupFields(st.GroupInfo), [][2]string{
		{"ack_floor", strconv.FormatInt(st.AckFloor, 10)},
		{"pending", strconv.FormatInt(st.Pending, 10)},
		{"expired", strconv.FormatInt(st.Expired, 10)},
		{"lag", strconv.FormatInt(st.Lag, 10)},
	}...))
}

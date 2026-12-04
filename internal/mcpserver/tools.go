package mcpserver

import (
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool definitions: the single source of truth for the MCP tools of
// spec-interfaces §6.2. The server registers exactly these (registerTools),
// and the generated "tools" docs topic is rendered from them, so the docs
// can't drift from the code. Schemas are inferred from the Go types by the
// SDK's jsonschema package (D-MCP), not generated from the .proto files.

// Encodings lists the payload encodings of R-32.
var Encodings = []string{"text", "base64"}

// Starts lists the fetch start positions of a new group (R-9).
var Starts = []string{"earliest", "latest"}

// Encoding is a payload encoding; its schema is an enum of Encodings.
type Encoding string

// StartName is a group start position; its schema is an enum of Starts.
type StartName string

// Tool inputs.

type ListTopicsInput struct{}

type TopicInput struct {
	Topic string `json:"topic" jsonschema:"Topic name"`
}

type PublishMessage struct {
	Payload  string            `json:"payload" jsonschema:"Message payload: UTF-8 text, or base64 when encoding is base64"`
	Encoding Encoding          `json:"encoding,omitempty" jsonschema:"How payload is encoded: text (default) or base64 for binary data"`
	Headers  map[string]string `json:"headers,omitempty" jsonschema:"Optional string headers"`
}

type PublishInput struct {
	Topic    string           `json:"topic" jsonschema:"Topic name; created with the default settings when missing and auto-create is on"`
	Messages []PublishMessage `json:"messages" jsonschema:"Messages to append, in order, as one batch: 1-1000 messages"`
}

type PeekInput struct {
	Topic      string `json:"topic" jsonschema:"Topic name"`
	FromOffset int64  `json:"from_offset,omitempty" jsonschema:"First offset to read; 0 or omitted reads from the earliest available message"`
	Max        int    `json:"max,omitempty" jsonschema:"Most messages to return, 1-1000; default 10"`
}

type FetchInput struct {
	Topic       string    `json:"topic" jsonschema:"Topic name"`
	Group       string    `json:"group" jsonschema:"Consumer group name; created on its first fetch"`
	Max         int       `json:"max,omitempty" jsonschema:"Most deliveries to return, 1-1000; default 10"`
	WaitSeconds int       `json:"wait_seconds,omitempty" jsonschema:"Seconds to wait for a first message when none is available; 0 (default) returns at once; capped at 30"`
	Start       StartName `json:"start,omitempty" jsonschema:"Where a new group starts: earliest (default) or latest; ignored for an existing group"`
}

type AckItemInput struct {
	Offset        int64 `json:"offset" jsonschema:"Offset of the delivery"`
	DeliveryCount int   `json:"delivery_count,omitempty" jsonschema:"The delivery_count fetch returned for this delivery; a later attempt makes the item not_pending. 0 or omitted matches any attempt"`
}

type AckInput struct {
	Topic string         `json:"topic" jsonschema:"Topic name"`
	Group string         `json:"group" jsonschema:"Consumer group name"`
	Items []AckItemInput `json:"items" jsonschema:"Deliveries to settle"`
}

type NackInput struct {
	Topic        string         `json:"topic" jsonschema:"Topic name"`
	Group        string         `json:"group" jsonschema:"Consumer group name"`
	Items        []AckItemInput `json:"items" jsonschema:"Deliveries to give back"`
	DelaySeconds int            `json:"delay_seconds,omitempty" jsonschema:"Seconds before the messages are delivered again; default 0"`
	DeadLetter   bool           `json:"dead_letter,omitempty" jsonschema:"Move the messages to <topic>.dlq at once instead of retrying them"`
}

type GroupInput struct {
	Topic string `json:"topic" jsonschema:"Topic name"`
	Group string `json:"group" jsonschema:"Consumer group name"`
}

type TopicSettingsInput struct {
	Topic       string `json:"topic" jsonschema:"Topic name"`
	MaxAge      string `json:"max_age,omitempty" jsonschema:"Retention age as a Go duration such as 168h; 0 keeps messages forever"`
	MaxMessages *int64 `json:"max_messages,omitempty" jsonschema:"Most messages kept; the oldest beyond it are deleted; 0 means no cap"`
	AckWait     string `json:"ack_wait,omitempty" jsonschema:"How long a delivery stays pending before it is delivered again, as a Go duration from 1s to 12h"`
	MaxDeliver  *int   `json:"max_deliver,omitempty" jsonschema:"Delivery attempts before a message moves to <topic>.dlq; 0 means unlimited"`
}

type ResetGroupInput struct {
	Topic string `json:"topic" jsonschema:"Topic name"`
	Group string `json:"group" jsonschema:"Consumer group name"`
	To    string `json:"to" jsonschema:"Where the group continues: earliest, latest, an offset, or an RFC 3339 time (the first message published at or after it); pending deliveries are dropped"`
}

type ReplayDLQInput struct {
	Topic string `json:"topic" jsonschema:"Topic whose <topic>.dlq is replayed"`
	Max   int    `json:"max,omitempty" jsonschema:"Most messages to move back, 1-1000; default 1000"`
}

// Tool outputs.

type SettingsOutput struct {
	MaxAge      string `json:"max_age" jsonschema:"Retention age (Go duration); 0s keeps messages forever"`
	MaxMessages int64  `json:"max_messages" jsonschema:"Most messages kept; 0 means no cap"`
	AckWait     string `json:"ack_wait" jsonschema:"Pending time before redelivery (Go duration)"`
	MaxDeliver  int    `json:"max_deliver" jsonschema:"Attempts before dead-lettering; 0 means unlimited"`
}

type TopicOutput struct {
	Name      string         `json:"name" jsonschema:"Topic name"`
	CreatedAt string         `json:"created_at" jsonschema:"Creation time, RFC 3339 UTC"`
	Settings  SettingsOutput `json:"settings" jsonschema:"Topic settings"`
}

type TopicSummary struct {
	Name        string `json:"name" jsonschema:"Topic name"`
	Messages    int64  `json:"messages" jsonschema:"Messages stored"`
	FirstOffset int64  `json:"first_offset" jsonschema:"Earliest available offset; 0 when the topic is empty"`
	NextOffset  int64  `json:"next_offset" jsonschema:"Offset the next published message gets"`
	Groups      int    `json:"groups" jsonschema:"Number of consumer groups"`
}

type ListTopicsOutput struct {
	Topics []TopicSummary `json:"topics" jsonschema:"Every topic, dead-letter topics included, sorted by name"`
}

type TopicStatsOutput struct {
	Name        string         `json:"name" jsonschema:"Topic name"`
	CreatedAt   string         `json:"created_at" jsonschema:"Creation time, RFC 3339 UTC"`
	Settings    SettingsOutput `json:"settings" jsonschema:"Topic settings"`
	Messages    int64          `json:"messages" jsonschema:"Messages stored"`
	Bytes       int64          `json:"bytes" jsonschema:"Payload and header bytes stored"`
	FirstOffset int64          `json:"first_offset" jsonschema:"Earliest available offset; 0 when the topic is empty"`
	NextOffset  int64          `json:"next_offset" jsonschema:"Offset the next published message gets"`
	Groups      []string       `json:"groups" jsonschema:"Consumer group names"`
}

type PublishOutput struct {
	Offsets []int64 `json:"offsets" jsonschema:"Offsets of the published messages, in input order"`
}

type MessageOutput struct {
	Offset      int64             `json:"offset" jsonschema:"Message offset"`
	PublishedAt string            `json:"published_at" jsonschema:"Publish time, RFC 3339 UTC"`
	Headers     map[string]string `json:"headers" jsonschema:"Message headers"`
	Payload     string            `json:"payload" jsonschema:"Payload: text when valid UTF-8, else base64"`
	Encoding    Encoding          `json:"encoding" jsonschema:"text or base64"`
}

type PeekOutput struct {
	Messages []MessageOutput `json:"messages" jsonschema:"Messages in offset order; continue from the last offset + 1"`
}

type DeliveryOutput struct {
	Topic         string            `json:"topic" jsonschema:"Topic name"`
	Group         string            `json:"group" jsonschema:"Consumer group name"`
	Offset        int64             `json:"offset" jsonschema:"Message offset; pass it to ack, nack or extend"`
	DeliveryCount int               `json:"delivery_count" jsonschema:"Attempt number, 1 for the first delivery; pass it with the offset to ack, nack or extend"`
	PublishedAt   string            `json:"published_at" jsonschema:"Publish time, RFC 3339 UTC"`
	AckDeadline   string            `json:"ack_deadline" jsonschema:"Settle (ack, nack or extend) before this time, RFC 3339 UTC, or the message is delivered again"`
	Headers       map[string]string `json:"headers" jsonschema:"Message headers"`
	Payload       string            `json:"payload" jsonschema:"Payload: text when valid UTF-8, else base64"`
	Encoding      Encoding          `json:"encoding" jsonschema:"text or base64"`
}

type FetchOutput struct {
	Deliveries []DeliveryOutput `json:"deliveries" jsonschema:"Deliveries; empty when nothing was available within wait_seconds"`
}

type AckOutput struct {
	Acked      []int64 `json:"acked" jsonschema:"Offsets acknowledged"`
	NotPending []int64 `json:"not_pending" jsonschema:"Offsets that were not pending at that attempt: already settled, unknown, or redelivered since"`
}

type NackOutput struct {
	Nacked     []int64 `json:"nacked" jsonschema:"Offsets given back (or dead-lettered)"`
	NotPending []int64 `json:"not_pending" jsonschema:"Offsets that were not pending at that attempt"`
}

type ExtendOutput struct {
	Extended   []int64 `json:"extended" jsonschema:"Offsets whose ack deadline restarted"`
	NotPending []int64 `json:"not_pending" jsonschema:"Offsets that were not pending at that attempt"`
}

type GroupSummary struct {
	Name       string `json:"name" jsonschema:"Consumer group name"`
	NextOffset int64  `json:"next_offset" jsonschema:"Next offset the group is given"`
	AckFloor   int64  `json:"ack_floor" jsonschema:"Every offset below it is settled"`
	Pending    int64  `json:"pending" jsonschema:"Deliveries in flight"`
	Lag        int64  `json:"lag" jsonschema:"Available messages not yet delivered to the group"`
}

type ListGroupsOutput struct {
	Groups []GroupSummary `json:"groups" jsonschema:"The topic's consumer groups, sorted by name"`
}

type GroupOutput struct {
	Topic      string `json:"topic" jsonschema:"Topic name"`
	Name       string `json:"name" jsonschema:"Consumer group name"`
	CreatedAt  string `json:"created_at" jsonschema:"Creation time, RFC 3339 UTC"`
	NextOffset int64  `json:"next_offset" jsonschema:"Next offset the group is given"`
}

type GroupStatsOutput struct {
	Topic      string `json:"topic" jsonschema:"Topic name"`
	Name       string `json:"name" jsonschema:"Consumer group name"`
	CreatedAt  string `json:"created_at" jsonschema:"Creation time, RFC 3339 UTC"`
	NextOffset int64  `json:"next_offset" jsonschema:"Next offset the group is given"`
	AckFloor   int64  `json:"ack_floor" jsonschema:"Every offset below it is settled"`
	Pending    int64  `json:"pending" jsonschema:"Deliveries in flight"`
	Expired    int64  `json:"expired" jsonschema:"In-flight deliveries past their ack deadline, due for redelivery"`
	Lag        int64  `json:"lag" jsonschema:"Available messages not yet delivered to the group"`
}

type DoneOutput struct {
	Message string `json:"message" jsonschema:"What was done"`
}

type ReplayDLQOutput struct {
	Replayed int `json:"replayed" jsonschema:"Messages moved from <topic>.dlq back to the topic"`
}

// toolSpec is one tool: its definition, whether it is an admin tool, an
// example call for the docs, and how to register its handler.
type toolSpec struct {
	tool     *mcp.Tool
	admin    bool
	example  map[string]any
	register func(s *Server, srv *mcp.Server, t *mcp.Tool)
}

// schemaOptions renders Encoding and StartName as string enums.
var schemaOptions = &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[Encoding]():  {Type: "string", Enum: toAny(Encodings)},
	reflect.TypeFor[StartName](): {Type: "string", Enum: toAny(Starts)},
}}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// schemaFor returns the JSON Schema of T, for tool inputs and outputs.
func schemaFor[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](schemaOptions)
	if err != nil {
		// The types are fixed above; a failure is a programming error that
		// every test run catches.
		panic(fmt.Sprintf("jsonschema for %v: %v", reflect.TypeFor[T](), err))
	}
	return s
}

// Annotation sets (spec-interfaces §6.2). Every tool is closed-world: it
// only touches this goi server.
func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: new(false)}
}

func writing(title string, destructive, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		DestructiveHint: new(destructive),
		IdempotentHint:  idempotent,
		OpenWorldHint:   new(false),
	}
}

// newSpec builds a toolSpec for a typed handler.
func newSpec[In, Out any](
	name, description string,
	annotations *mcp.ToolAnnotations,
	admin bool,
	example map[string]any,
	handler func(s *Server) mcp.ToolHandlerFor[In, Out],
) toolSpec {
	return toolSpec{
		tool: &mcp.Tool{
			Name:         name,
			Description:  description,
			Annotations:  annotations,
			InputSchema:  schemaFor[In](),
			OutputSchema: schemaFor[Out](),
		},
		admin:   admin,
		example: example,
		register: func(s *Server, srv *mcp.Server, t *mcp.Tool) {
			mcp.AddTool(srv, t, handler(s))
		},
	}
}

// toolSpecs returns every tool, in the order of spec-interfaces §6.2: the
// ten always registered, then the seven admin tools (registered only with
// MCP_ADMIN).
func toolSpecs() []toolSpec {
	return []toolSpec{
		newSpec("list_topics",
			"List every topic (dead-letter topics included) with its message count, offsets and number of consumer groups.",
			readOnly("List topics"), false, map[string]any{},
			func(s *Server) mcp.ToolHandlerFor[ListTopicsInput, ListTopicsOutput] { return s.listTopics }),
		newSpec("topic_stats",
			"Show one topic's settings, offsets, size and consumer groups.",
			readOnly("Topic stats"), false, map[string]any{"topic": "orders"},
			func(s *Server) mcp.ToolHandlerFor[TopicInput, TopicStatsOutput] { return s.topicStats }),
		newSpec("publish",
			"Append messages to a topic as one batch and return their offsets. Payloads are UTF-8 text by default; send binary data base64-encoded with encoding base64.",
			writing("Publish", false, false), false,
			map[string]any{"topic": "orders", "messages": []any{map[string]any{"payload": `{"id":1}`, "headers": map[string]any{"source": "agent"}}}},
			func(s *Server) mcp.ToolHandlerFor[PublishInput, PublishOutput] { return s.publish }),
		newSpec("peek",
			"Read a topic's messages from an offset without consuming them; no consumer group changes. Returns up to max messages (default 10), cut short at MCP_MAX_RESULT_BYTES (at least one message).",
			readOnly("Peek"), false, map[string]any{"topic": "orders", "from_offset": 1, "max": 10},
			func(s *Server) mcp.ToolHandlerFor[PeekInput, PeekOutput] { return s.peek }),
		newSpec("fetch",
			"Deliver up to max messages (default 10) of a topic to a consumer group, waiting up to wait_seconds (max 30) for a first one. Each delivery stays pending until its ack_deadline: settle it with ack (done), nack (retry) or extend (more time), passing its offset and delivery_count; otherwise it is delivered again. The result is cut short at MCP_MAX_RESULT_BYTES (at least one delivery).",
			writing("Fetch", false, false), false, map[string]any{"topic": "orders", "group": "billing", "max": 10, "wait_seconds": 5},
			func(s *Server) mcp.ToolHandlerFor[FetchInput, FetchOutput] { return s.fetch }),
		newSpec("ack",
			"Acknowledge deliveries: the group is done with them. Items name the offset and the delivery_count fetch returned; an item that no longer matches a pending delivery is reported in not_pending, not as an error.",
			writing("Ack", false, true), false,
			map[string]any{"topic": "orders", "group": "billing", "items": []any{map[string]any{"offset": 1, "delivery_count": 1}}},
			func(s *Server) mcp.ToolHandlerFor[AckInput, AckOutput] { return s.ack }),
		newSpec("nack",
			"Give deliveries back: they are delivered again after delay_seconds, or moved to <topic>.dlq at once with dead_letter. Items that no longer match a pending delivery are reported in not_pending.",
			writing("Nack", false, false), false,
			map[string]any{"topic": "orders", "group": "billing", "items": []any{map[string]any{"offset": 1, "delivery_count": 1}}, "delay_seconds": 10},
			func(s *Server) mcp.ToolHandlerFor[NackInput, NackOutput] { return s.nack }),
		newSpec("extend",
			"Restart the ack deadline of deliveries still being worked on (a full ack_wait from now), without counting a new attempt.",
			writing("Extend", false, true), false,
			map[string]any{"topic": "orders", "group": "billing", "items": []any{map[string]any{"offset": 1, "delivery_count": 1}}},
			func(s *Server) mcp.ToolHandlerFor[AckInput, ExtendOutput] { return s.extend }),
		newSpec("list_groups",
			"List a topic's consumer groups with their next offset, ack floor, in-flight count and lag.",
			readOnly("List groups"), false, map[string]any{"topic": "orders"},
			func(s *Server) mcp.ToolHandlerFor[TopicInput, ListGroupsOutput] { return s.listGroups }),
		newSpec("group_stats",
			"Show one consumer group's cursor, ack floor, in-flight and expired deliveries, and lag.",
			readOnly("Group stats"), false, map[string]any{"topic": "orders", "group": "billing"},
			func(s *Server) mcp.ToolHandlerFor[GroupInput, GroupStatsOutput] { return s.groupStats }),

		newSpec("create_topic",
			"Create a topic; settings left out take the server defaults. Fails with already_exists for an existing topic. Admin tool (MCP_ADMIN).",
			writing("Create topic", false, false), true,
			map[string]any{"topic": "orders", "max_age": "72h", "ack_wait": "1m", "max_deliver": 5},
			func(s *Server) mcp.ToolHandlerFor[TopicSettingsInput, TopicOutput] { return s.createTopic }),
		newSpec("update_topic",
			"Change a topic's settings; settings left out stay as they are. Admin tool (MCP_ADMIN).",
			writing("Update topic", false, true), true,
			map[string]any{"topic": "orders", "max_messages": 100000},
			func(s *Server) mcp.ToolHandlerFor[TopicSettingsInput, TopicOutput] { return s.updateTopic }),
		newSpec("delete_topic",
			"Delete a topic with its messages, consumer groups and pending deliveries (its <topic>.dlq stays). This cannot be undone. Admin tool (MCP_ADMIN).",
			writing("Delete topic", true, false), true, map[string]any{"topic": "orders"},
			func(s *Server) mcp.ToolHandlerFor[TopicInput, DoneOutput] { return s.deleteTopic }),
		newSpec("purge_topic",
			"Delete every message of a topic and move every group to the topic's next offset with nothing pending. This cannot be undone. Admin tool (MCP_ADMIN).",
			writing("Purge topic", true, false), true, map[string]any{"topic": "orders"},
			func(s *Server) mcp.ToolHandlerFor[TopicInput, DoneOutput] { return s.purgeTopic }),
		newSpec("reset_group",
			"Move a consumer group to earliest, latest, an offset or a time, dropping its pending deliveries. Admin tool (MCP_ADMIN).",
			writing("Reset group", true, false), true, map[string]any{"topic": "orders", "group": "billing", "to": "earliest"},
			func(s *Server) mcp.ToolHandlerFor[ResetGroupInput, GroupOutput] { return s.resetGroup }),
		newSpec("delete_group",
			"Delete a consumer group and its pending deliveries. This cannot be undone. Admin tool (MCP_ADMIN).",
			writing("Delete group", true, false), true, map[string]any{"topic": "orders", "group": "billing"},
			func(s *Server) mcp.ToolHandlerFor[GroupInput, DoneOutput] { return s.deleteGroup }),
		newSpec("replay_dlq",
			"Move up to max of the oldest messages of <topic>.dlq back to the topic as new messages, with their original headers. Admin tool (MCP_ADMIN).",
			writing("Replay DLQ", false, false), true, map[string]any{"topic": "orders", "max": 10},
			func(s *Server) mcp.ToolHandlerFor[ReplayDLQInput, ReplayDLQOutput] { return s.replayDLQ }),
	}
}

// registerTools registers the always-on tools, and the admin tools when
// admin is on.
func (s *Server) registerTools(srv *mcp.Server) {
	for _, sp := range toolSpecs() {
		if sp.admin && !s.admin {
			continue
		}
		sp.register(s, srv, sp.tool)
	}
}

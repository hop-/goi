// Package mcpserver is goi's MCP server: the tools of spec-interfaces §6.2,
// written once against a Backend and served over streamable HTTP inside
// the server and over stdio by the "goi mcp" bridge (R-31).
package mcpserver

import (
	"context"

	"github.com/hop-/goi/internal/broker"
)

// The values a Backend passes. They are the broker's types, named here so
// the tool handlers depend only on Backend (R-31): the in-process backend
// passes them through, and the remote backend converts the client
// library's types to them.
type (
	NewMessage     = broker.NewMessage
	Message        = broker.Message
	Delivery       = broker.Delivery
	FetchRequest   = broker.FetchRequest
	AckItem        = broker.AckItem
	AckResult      = broker.AckResult
	NackRequest    = broker.NackRequest
	NackResult     = broker.NackResult
	ExtendResult   = broker.ExtendResult
	TopicInfo      = broker.TopicInfo
	TopicSettings  = broker.TopicSettings
	SettingsUpdate = broker.SettingsUpdate
	TopicStats     = broker.TopicStats
	GroupInfo      = broker.GroupInfo
	GroupStats     = broker.GroupStats
	ResetTarget    = broker.ResetTarget
	Start          = broker.Start
)

// Backend is what the tools call: the broker's request methods. Errors
// wrap the broker's sentinel errors (broker.ErrNotFound, ...), which is how
// the tools pick an error code (R-34).
type Backend interface {
	Publish(ctx context.Context, topic string, msgs []NewMessage) ([]int64, error)
	// Fetch delivers messages to a group. FetchRequest.MaxBytes is a
	// byte bound the backend applies when it can; the tools trim the
	// result to it either way.
	Fetch(ctx context.Context, req FetchRequest) ([]Delivery, error)
	Ack(ctx context.Context, topic, group string, items []AckItem) (AckResult, error)
	Nack(ctx context.Context, req NackRequest) (NackResult, error)
	Extend(ctx context.Context, topic, group string, items []AckItem) (ExtendResult, error)
	// Peek reads messages; maxBytes bounds the result like
	// FetchRequest.MaxBytes (0: the server's bound). The tools trim the
	// result to it either way.
	Peek(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]Message, error)
	ListTopics(ctx context.Context) ([]TopicInfo, error)
	TopicStats(ctx context.Context, topic string) (TopicStats, error)
	ListGroups(ctx context.Context, topic string) ([]GroupInfo, error)
	GroupStats(ctx context.Context, topic, group string) (GroupStats, error)

	CreateTopic(ctx context.Context, topic string, upd SettingsUpdate) (TopicInfo, error)
	UpdateTopic(ctx context.Context, topic string, upd SettingsUpdate) (TopicInfo, error)
	DeleteTopic(ctx context.Context, topic string) error
	PurgeTopic(ctx context.Context, topic string) error
	ResetGroup(ctx context.Context, topic, group string, to ResetTarget) (GroupInfo, error)
	DeleteGroup(ctx context.Context, topic, group string) error
	ReplayDLQ(ctx context.Context, topic string, limit int) (int, error)
}

// BrokerBackend is the in-process Backend of the server's MCP HTTP
// listener: every call goes straight to the broker.
type BrokerBackend struct {
	*broker.Broker
}

var _ Backend = BrokerBackend{}

// errNotFound is the sentinel of not_found errors from either backend.
var errNotFound = broker.ErrNotFound

// Broker constants the tools apply.
const (
	StartEarliest    = broker.StartEarliest
	StartLatest      = broker.StartLatest
	ResetEarliest    = broker.ResetEarliest
	ResetLatest      = broker.ResetLatest
	ResetOffset      = broker.ResetOffset
	ResetTime        = broker.ResetTime
	MaxFetchMessages = broker.MaxFetchMessages // largest fetch and peek max (R-21)
	MaxWait          = broker.MaxWait          // longest fetch wait (R-11, R-32)
)

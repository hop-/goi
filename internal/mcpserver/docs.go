package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hop-/goi/internal/docs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Agent-facing documentation generated from the tool definitions and the
// error codes: the "tools" and "errors" docs topics, the server
// instructions, and the goi://docs resources.

// DocsURIPrefix is the URI prefix of the docs resources.
const DocsURIPrefix = "goi://docs/"

// ToolDoc is the structured form of one tool in the tools topic.
type ToolDoc struct {
	Name         string               `json:"name"`
	Description  string               `json:"description"`
	Admin        bool                 `json:"admin"`
	Annotations  *mcp.ToolAnnotations `json:"annotations"`
	InputSchema  any                  `json:"inputSchema"`
	OutputSchema any                  `json:"outputSchema"`
	Example      map[string]any       `json:"example"`
}

// ToolDocs returns the documentation of every tool, admin tools included,
// in registration order.
func ToolDocs() []ToolDoc {
	specs := toolSpecs()
	out := make([]ToolDoc, len(specs))
	for i, sp := range specs {
		out[i] = ToolDoc{
			Name:         sp.tool.Name,
			Description:  sp.tool.Description,
			Admin:        sp.admin,
			Annotations:  sp.tool.Annotations,
			InputSchema:  sp.tool.InputSchema,
			OutputSchema: sp.tool.OutputSchema,
			Example:      sp.example,
		}
	}
	return out
}

// DocsTopics returns every docs topic in display order, with the
// generated tool and error code references in place.
func DocsTopics() ([]docs.Topic, error) {
	topics, err := docs.All()
	if err != nil {
		return nil, err
	}
	for i := range topics {
		topics[i] = withGenerated(topics[i])
	}
	return topics, nil
}

// DocsTopic returns one topic as DocsTopics renders it.
func DocsTopic(name string) (docs.Topic, error) {
	t, err := docs.Get(name)
	if err != nil {
		return docs.Topic{}, err
	}
	return withGenerated(t), nil
}

// withGenerated replaces t's generated-content marker, if any.
func withGenerated(t docs.Topic) docs.Topic {
	switch t.Name {
	case docs.ToolsTopic:
		t.Content = strings.Replace(t.Content, docs.ToolsMarker, renderTools(ToolDocs()), 1)
	case docs.ErrorsTopic:
		t.Content = strings.Replace(t.Content, docs.ErrorsMarker, renderErrors(), 1)
	}
	return t
}

// renderTools renders the tool reference as markdown.
func renderTools(tools []ToolDoc) string {
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	for _, t := range tools {
		fmt.Fprintf(&b, "- `%s`: %s\n", t.Name, annotationSummary(t))
	}
	for _, t := range tools {
		fmt.Fprintf(&b, "\n## %s\n\n%s\n\n", t.Name, t.Description)
		fmt.Fprintf(&b, "Annotations: %s.\n\n", annotationSummary(t))
		writeJSONBlock(&b, "Example arguments", t.Example)
		writeJSONBlock(&b, "Input schema", t.InputSchema)
		writeJSONBlock(&b, "Output schema", t.OutputSchema)
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func annotationSummary(t ToolDoc) string {
	var parts []string
	if t.Admin {
		parts = append(parts, "admin (MCP_ADMIN)")
	}
	a := t.Annotations
	switch {
	case a == nil:
		parts = append(parts, "no annotations")
	case a.ReadOnlyHint:
		parts = append(parts, "read-only")
	default:
		parts = append(parts, "writes")
		if a.DestructiveHint != nil && *a.DestructiveHint {
			parts = append(parts, "destructive")
		}
		if a.IdempotentHint {
			parts = append(parts, "idempotent")
		}
	}
	return strings.Join(parts, ", ")
}

func writeJSONBlock(b *strings.Builder, title string, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// Schemas and examples are plain data; this can't happen.
		data = fmt.Appendf(nil, "%q", err.Error())
	}
	fmt.Fprintf(b, "%s:\n\n```json\n%s\n```\n\n", title, data)
}

// renderErrors renders the error code reference as markdown, from
// ErrorCodes.
func renderErrors() string {
	var b strings.Builder
	b.WriteString("| Code | Meaning and what to do |\n| --- | --- |\n")
	for _, c := range ErrorCodes {
		fmt.Fprintf(&b, "| `%s` | %s |\n", c, ErrorCodeDescriptions[c])
	}
	return b.String()
}

// Instructions returns the server instructions sent to MCP clients: the
// agent loop in a few lines, pointing to the docs resources.
func Instructions() string {
	var b strings.Builder
	b.WriteString(`goi is a message queue: topics hold messages by offset; consumer groups read them, each message delivered at least once.

Loop:
1. fetch {"topic", "group"} returns up to 10 deliveries (wait_seconds up to 30 to wait for one).
2. Do the work for each delivery.
3. ack {"topic", "group", "items": [{"offset", "delivery_count"}]} when done; nack to retry (delay_seconds) or dead-letter (dead_letter); extend before ack_deadline for more time. Unsettled deliveries come back after ack_deadline, up to max_deliver attempts, then go to <topic>.dlq.

publish {"topic", "messages": [{"payload"}]} adds messages (encoding base64 for binary). peek reads without consuming. list_topics, topic_stats, list_groups and group_stats inspect. Errors start with a code such as [not_found].

Full documentation (read as resources):
`)
	for _, name := range docs.Names {
		fmt.Fprintf(&b, "- %s%s\n", DocsURIPrefix, name)
	}
	return b.String()
}

// registerDocsResources registers one text/markdown resource per docs
// topic at goi://docs/<topic>.
func registerDocsResources(srv *mcp.Server) error {
	topics, err := DocsTopics()
	if err != nil {
		return err
	}
	for _, t := range topics {
		uri := DocsURIPrefix + t.Name
		content := t.Content
		srv.AddResource(&mcp.Resource{
			URI:         uri,
			Name:        t.Name,
			Title:       t.Title,
			Description: t.Summary,
			MIMEType:    "text/markdown",
		}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
				{URI: uri, MIMEType: "text/markdown", Text: content},
			}}, nil
		})
	}
	return nil
}

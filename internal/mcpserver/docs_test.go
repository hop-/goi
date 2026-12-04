package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/hop-/goi/internal/docs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AC-22: the tools topic is generated from the tool definitions and lists
// every tool with its schemas and an example; nothing can drift.
func TestToolsTopicComplete(t *testing.T) {
	tp, err := DocsTopic(docs.ToolsTopic)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tp.Content, docs.ToolsMarker) {
		t.Fatal("tools marker left in the topic")
	}
	tools := ToolDocs()
	if len(tools) != len(alwaysTools)+len(adminTools) {
		t.Errorf("ToolDocs: %d tools", len(tools))
	}
	for _, td := range tools {
		if !strings.Contains(tp.Content, td.Name) {
			t.Errorf("tools topic doesn't mention %s", td.Name)
		}
		if td.Description == "" || td.InputSchema == nil || td.OutputSchema == nil || td.Annotations == nil || td.Example == nil {
			t.Errorf("tool %s doc incomplete: %+v", td.Name, td)
		}
		for _, a := range adminTools {
			if a == td.Name && !td.Admin {
				t.Errorf("%s not marked admin", td.Name)
			}
		}
	}
}

// AC-22: the errors topic lists every code with its description.
func TestErrorsTopicComplete(t *testing.T) {
	tp, err := DocsTopic(docs.ErrorsTopic)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tp.Content, docs.ErrorsMarker) {
		t.Fatal("errors marker left in the topic")
	}
	for _, c := range ErrorCodes {
		if !strings.Contains(tp.Content, c) || !strings.Contains(tp.Content, ErrorCodeDescriptions[c]) {
			t.Errorf("errors topic lacks %s or its description", c)
		}
	}
	if _, err := DocsTopic("nope"); err == nil {
		t.Error("unknown topic accepted")
	}
	all, err := DocsTopics()
	if err != nil || len(all) != len(docs.Names) {
		t.Fatalf("DocsTopics: %d, %v", len(all), err)
	}
	for _, tp := range all {
		if strings.Contains(tp.Content, "<!-- generated") {
			t.Errorf("topic %s keeps a generated marker", tp.Name)
		}
	}
}

// AC-22: instructions name the docs; every topic is a goi://docs resource.
func TestDocsResources(t *testing.T) {
	cs, _ := session(t, Options{})
	got := cs.InitializeResult().Instructions
	if got == "" || !strings.Contains(got, DocsURIPrefix) {
		t.Errorf("instructions %q don't point at the docs resources", got)
	}
	// R-35: the instructions give the fetch -> work -> ack loop.
	for _, w := range []string{"fetch", "ack", "nack", "extend", "dlq"} {
		if !strings.Contains(got, w) {
			t.Errorf("instructions don't mention %s", w)
		}
	}
	for _, name := range docs.Names {
		if !strings.Contains(got, DocsURIPrefix+name) {
			t.Errorf("instructions don't list %s", name)
		}
	}
	res, err := cs.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Resources) != len(docs.Names) {
		t.Errorf("%d resources, want %d", len(res.Resources), len(docs.Names))
	}
	for _, name := range docs.Names {
		r, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: DocsURIPrefix + name})
		if err != nil {
			t.Errorf("reading %s: %v", name, err)
			continue
		}
		want, _ := DocsTopic(name)
		if len(r.Contents) != 1 || r.Contents[0].Text != want.Content || r.Contents[0].MIMEType != "text/markdown" {
			t.Errorf("resource %s content differs from the topic", name)
		}
	}
	if _, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: DocsURIPrefix + "nope"}); err == nil {
		t.Error("unknown docs resource read")
	}
}

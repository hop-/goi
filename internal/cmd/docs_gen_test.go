package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hop-/goi/internal/docs"
	"github.com/hop-/goi/internal/mcpserver"
)

// AC-22: "goi docs" prints the generated tools and errors references, in
// text and JSON, one topic or all, never the raw markers.
func TestDocsGeneratedTopics(t *testing.T) {
	check := func(name, out string) {
		t.Helper()
		if strings.Contains(out, "<!-- generated") {
			t.Errorf("%s: generated marker left", name)
		}
	}
	wantTools := func(name, out string) {
		t.Helper()
		for _, td := range mcpserver.ToolDocs() {
			if !strings.Contains(out, td.Name) {
				t.Errorf("%s: tool %s missing", name, td.Name)
			}
		}
	}
	wantErrors := func(name, out string) {
		t.Helper()
		for _, c := range mcpserver.ErrorCodes {
			if !strings.Contains(out, c) {
				t.Errorf("%s: error code %s missing", name, c)
			}
		}
	}
	for _, format := range []string{"md", "json"} {
		code, out, errOut := run(t, context.Background(), nil, "docs", docs.ToolsTopic, "-f", format)
		if code != 0 {
			t.Fatalf("docs tools -f %s: exit %d %s", format, code, errOut)
		}
		check("docs tools", out)
		wantTools("docs tools", out)
		if format == "json" {
			var tp docs.Topic
			if err := json.Unmarshal([]byte(out), &tp); err != nil || tp.Name != docs.ToolsTopic {
				t.Errorf("docs tools json: %v", err)
			}
		}
		code, out, _ = run(t, context.Background(), nil, "docs", docs.ErrorsTopic, "-f", format)
		if code != 0 {
			t.Fatalf("docs errors: exit %d", code)
		}
		check("docs errors", out)
		wantErrors("docs errors", out)

		code, out, _ = run(t, context.Background(), nil, "docs", "--all", "-f", format)
		if code != 0 {
			t.Fatalf("docs --all: exit %d", code)
		}
		check("docs --all", out)
		wantTools("docs --all", out)
		wantErrors("docs --all", out)
	}
	// F-067: "goi docs tools" prints exactly the rendered topic, not just
	// the tool names.
	code, out, _ := run(t, context.Background(), nil, "docs", docs.ToolsTopic)
	tools, err := mcpserver.DocsTopic(docs.ToolsTopic)
	if err != nil || code != 0 || out != tools.Content {
		t.Errorf("docs tools: exit %d, matches DocsTopic %v (%v)", code, out == tools.Content, err)
	}
	code, out, _ = run(t, context.Background(), nil, "docs", "mcp")
	want, err := mcpserver.DocsTopic("mcp")
	if err != nil || code != 0 || out != want.Content || !strings.Contains(out, "goi mcp") {
		t.Errorf("docs mcp: exit %d, matches topic %v", code, out == want.Content)
	}
}

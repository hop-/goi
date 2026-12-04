package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hop-/goi/internal/docs"
	"github.com/hop-/goi/internal/mcpserver"
	"github.com/spf13/cobra"
)

func newDocsCmd() *cobra.Command {
	var (
		all    bool
		format string
	)
	c := &cobra.Command{
		Use:   "docs [topic]",
		Short: "Print the built-in documentation for AI agents and humans",
		Long: `Print goi's built-in documentation. Without a topic it lists the topics;
with a topic it prints that topic as markdown.

Topics: ` + strings.Join(docs.Names, ", ") + `.

The config, tools and errors topics are generated from this binary's
settings, MCP tool definitions and error codes, so they always match it.
The same topics are the MCP resources goi://docs/<topic>. docs never opens
storage, so it works while a server is running.`,
		Example: `  goi docs                        # list the topics
  goi docs config                 # print one topic (markdown)
  goi docs config --format json   # one topic as JSON
  goi docs tools                  # the MCP tools with their schemas
  goi docs --all                  # every topic, in order`,
		Args:      cobra.MaximumNArgs(1),
		ValidArgs: docs.Names,
		RunE: func(cmd *cobra.Command, args []string) error {
			topic := ""
			if len(args) == 1 {
				topic = args[0]
			}
			if format != "md" && format != "json" {
				return fmt.Errorf("invalid --format %q: use md or json", format)
			}
			if all && topic != "" {
				return errors.New("give a topic or --all, not both")
			}
			cmd.SilenceUsage = true
			return printDocs(cmd.OutOrStdout(), topic, all, format)
		},
	}
	c.Flags().BoolVarP(&all, "all", "a", false, "print every topic, in order")
	c.Flags().StringVarP(&format, "format", "f", "md", "output format: md or json")
	return c
}

// indexEntry is one topic of the JSON index.
type indexEntry struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

// printDocs writes the index (no topic, not all), one topic, or every topic
// to w in format "md" or "json". Nothing is written on error.
func printDocs(w io.Writer, topic string, all bool, format string) error {
	var out []byte
	if topic != "" {
		t, err := mcpserver.DocsTopic(topic)
		if err != nil {
			return err
		}
		if format == "json" {
			out, err = toJSON(t)
			if err != nil {
				return err
			}
		} else {
			out = []byte(t.Content)
		}
		_, err = w.Write(out)
		return err
	}

	topics, err := mcpserver.DocsTopics()
	if err != nil {
		return err
	}
	switch {
	case all && format == "json":
		out, err = toJSON(topics)
	case all:
		var b strings.Builder
		for i, t := range topics {
			if i > 0 {
				b.WriteString("\n---\n\n")
			}
			b.WriteString(t.Content)
		}
		out = []byte(b.String())
	case format == "json":
		idx := make([]indexEntry, len(topics))
		for i, t := range topics {
			idx[i] = indexEntry{Name: t.Name, Title: t.Title, Summary: t.Summary}
		}
		out, err = toJSON(idx)
	default:
		out = []byte("goi documentation topics:\n\n" + docs.Index(topics) +
			"\nRun 'goi docs <topic>' to read one, or 'goi docs --all' for everything.\n")
	}
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

func toJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding docs: %w", err)
	}
	return append(data, '\n'), nil
}

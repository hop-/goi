// Package docs holds goi's built-in, agent-facing documentation: the topics
// printed by "goi docs" (and, from the MCP stage on, served as
// goi://docs/<topic> resources). Topics are markdown files with front
// matter, embedded in the binary. The config topic's reference tables are
// generated from the internal/config settings table, so they always match
// the flags and environment variables of this binary.
package docs

import (
	"bufio"
	"embed"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hop-/goi/internal/config"
)

//go:embed topics/*.md
var topicFS embed.FS

// Names lists every topic in display order.
var Names = []string{"overview", "config"}

// ConfigTopic is the topic whose tables are generated from the settings.
const ConfigTopic = "config"

// Topic is one documentation topic.
type Topic struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Content string `json:"content"` // markdown, without the front matter
}

// ErrUnknownTopic is returned (wrapped) by Get for a name not in Names.
var ErrUnknownTopic = errors.New("unknown docs topic")

// Get returns the topic name, with generated content filled in.
func Get(name string) (Topic, error) {
	if !slices.Contains(Names, name) {
		return Topic{}, fmt.Errorf("%w %q (topics: %s)", ErrUnknownTopic, name, strings.Join(Names, ", "))
	}
	raw, err := topicFS.ReadFile("topics/" + name + ".md")
	if err != nil {
		return Topic{}, fmt.Errorf("reading docs topic %q: %w", name, err)
	}
	t, err := parse(string(raw))
	if err != nil {
		return Topic{}, fmt.Errorf("parsing docs topic %q: %w", name, err)
	}
	if t.Name != name {
		return Topic{}, fmt.Errorf("parsing docs topic %q: front matter name is %q", name, t.Name)
	}
	if name == ConfigTopic {
		t.Content = strings.NewReplacer(
			"<!-- generated:server -->", config.Markdown(config.ScopeServer),
			"<!-- generated:client -->", config.Markdown(config.ScopeClient),
		).Replace(t.Content)
	}
	return t, nil
}

// All returns every topic in display order.
func All() ([]Topic, error) {
	out := make([]Topic, 0, len(Names))
	for _, n := range Names {
		t, err := Get(n)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// Index renders the topic list, one "name — summary" line per topic.
func Index(topics []Topic) string {
	var b strings.Builder
	width := 0
	for _, t := range topics {
		width = max(width, len(t.Name))
	}
	for _, t := range topics {
		fmt.Fprintf(&b, "  %-*s — %s\n", width, t.Name, t.Summary)
	}
	return b.String()
}

// parse splits a topic file into its front matter (name, title, summary;
// one "key: value" per line between "---" lines) and its content.
func parse(raw string) (Topic, error) {
	rest, ok := strings.CutPrefix(raw, "---\n")
	if !ok {
		return Topic{}, errors.New("missing front matter")
	}
	header, content, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return Topic{}, errors.New("unterminated front matter")
	}
	var t Topic
	sc := bufio.NewScanner(strings.NewReader(header))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return Topic{}, fmt.Errorf("front matter line %q: want key: value", line)
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "name":
			t.Name = value
		case "title":
			t.Title = value
		case "summary":
			t.Summary = value
		default:
			return Topic{}, fmt.Errorf("front matter: unknown key %q", key)
		}
	}
	if err := sc.Err(); err != nil {
		return Topic{}, fmt.Errorf("reading front matter: %w", err)
	}
	if t.Name == "" || t.Title == "" || t.Summary == "" {
		return Topic{}, errors.New("front matter needs name, title, and summary")
	}
	t.Content = strings.TrimLeft(content, "\n")
	return t, nil
}

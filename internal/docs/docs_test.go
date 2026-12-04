package docs

import (
	"errors"
	"strings"
	"testing"

	"github.com/hop-/goi/internal/config"
)

func TestEveryTopicLoads(t *testing.T) {
	topics, err := All()
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) != len(Names) {
		t.Fatalf("All returned %d topics, want %d", len(topics), len(Names))
	}
	for i, tp := range topics {
		if tp.Name != Names[i] {
			t.Errorf("topic %d is %q, want %q (display order)", i, tp.Name, Names[i])
		}
		if tp.Title == "" || tp.Summary == "" || strings.TrimSpace(tp.Content) == "" {
			t.Errorf("topic %q has empty fields: %+v", tp.Name, tp)
		}
		if strings.HasPrefix(tp.Content, "---") || strings.HasPrefix(tp.Content, "\n") {
			t.Errorf("topic %q content keeps front matter or leading blank lines", tp.Name)
		}
	}
}

func TestShippedTopics(t *testing.T) {
	for _, name := range []string{"overview", "config"} {
		if _, err := Get(name); err != nil {
			t.Errorf("Get(%q): %v", name, err)
		}
	}
}

func TestUnknownTopic(t *testing.T) {
	_, err := Get("nope")
	if !errors.Is(err, ErrUnknownTopic) {
		t.Fatalf("err = %v, want ErrUnknownTopic", err)
	}
	for _, n := range Names {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q doesn't list topic %q", err, n)
		}
	}
}

// TestConfigTopicGenerated: the config topic carries the tables generated
// from the settings table, so docs and flags can't drift (AC-5).
func TestConfigTopicGenerated(t *testing.T) {
	tp, err := Get(ConfigTopic)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tp.Content, "<!-- generated") {
		t.Error("generated markers left in the config topic")
	}
	for _, scope := range []config.Scope{config.ScopeServer, config.ScopeClient} {
		if !strings.Contains(tp.Content, config.Markdown(scope)) {
			t.Errorf("config topic lacks the generated table of scope %d", scope)
		}
	}
	for _, s := range config.Settings() {
		if !strings.Contains(tp.Content, "`"+s.Env+"`") {
			t.Errorf("config topic doesn't document %s", s.Env)
		}
	}
}

func TestParse(t *testing.T) {
	good := "---\nname: x\ntitle: X\n\nsummary: about x\n---\n\n# X\nbody\n"
	tp, err := parse(good)
	if err != nil {
		t.Fatal(err)
	}
	if tp != (Topic{Name: "x", Title: "X", Summary: "about x", Content: "# X\nbody\n"}) {
		t.Errorf("parse = %+v", tp)
	}

	tests := []struct{ name, raw string }{
		{"no front matter", "# X\n"},
		{"unterminated", "---\nname: x\n"},
		{"bad line", "---\nname x\n---\n"},
		{"unknown key", "---\nname: x\ntitle: X\nsummary: s\nauthor: me\n---\n"},
		{"missing summary", "---\nname: x\ntitle: X\n---\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parse(tt.raw); err == nil {
				t.Errorf("parse(%q): no error", tt.raw)
			}
		})
	}
}

func TestIndex(t *testing.T) {
	got := Index([]Topic{{Name: "a", Summary: "first"}, {Name: "long", Summary: "second"}})
	want := "  a    — first\n  long — second\n"
	if got != want {
		t.Errorf("Index =\n%q\nwant\n%q", got, want)
	}
}

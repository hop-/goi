package scripts

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// pinRE matches a Go tool run at a pinned version: module path@vX.Y.Z.
var pinRE = regexp.MustCompile(`([a-z0-9.\-]+(?:/[A-Za-z0-9.\-_]+)+)@(v[0-9]+\.[0-9]+\.[0-9]+)`)

// pins returns the module@version pins found in text, by module; a module
// pinned at two versions in the same text is reported as both.
func pins(text string) map[string][]string {
	m := map[string][]string{}
	for _, sm := range pinRE.FindAllStringSubmatch(text, -1) {
		m[sm[1]] = append(m[sm[1]], sm[2])
	}
	return m
}

// The tool versions pinned in the Makefile (staticcheck, buf, actionlint)
// are pinned again in .github/workflows/test.yml, which runs the same
// commands; they must not drift apart (020 F-004). Every Makefile pin is
// used by the workflow at the same version, and neither file pins a
// Makefile tool at a second version. A Go tool that only test.yml runs
// has no Makefile pin to drift from and isn't checked.
func TestToolPinsMatch(t *testing.T) {
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join("..", rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	makefile := pins(read("Makefile"))
	workflow := pins(read(filepath.Join(".github", "workflows", "test.yml")))
	if len(makefile) == 0 {
		t.Fatal("no tool pins found in the Makefile")
	}
	for mod, vs := range makefile {
		want := vs[0]
		got, ok := workflow[mod]
		if !ok {
			t.Errorf("%s@%s is pinned in the Makefile but test.yml doesn't run it", mod, want)
			continue
		}
		for _, v := range vs[1:] {
			if v != want {
				t.Errorf("%s: the Makefile pins %s and also %s", mod, want, v)
			}
		}
		for _, v := range got {
			if v != want {
				t.Errorf("%s: the Makefile pins %s, test.yml uses %s", mod, want, v)
			}
		}
	}
}

// pins itself: the module and version of every pin, and a drift shows as
// two versions.
func TestPins(t *testing.T) {
	got := pins("STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@v0.8.2\n" +
		"run: go run github.com/bufbuild/buf/cmd/buf@v1.76.0 lint && go run github.com/bufbuild/buf/cmd/buf@v1.77.0 generate\n" +
		"uses: actions/checkout@v7\n")
	if v := got["honnef.co/go/tools/cmd/staticcheck"]; len(v) != 1 || v[0] != "v0.8.2" {
		t.Errorf("staticcheck pins = %v", v)
	}
	if v := got["github.com/bufbuild/buf/cmd/buf"]; len(v) != 2 || v[0] != "v1.76.0" || v[1] != "v1.77.0" {
		t.Errorf("buf pins = %v", v)
	}
	if len(got) != 2 {
		t.Errorf("pins = %v, want only the two Go tools (an action's major tag isn't a pin)", got)
	}
}

// Package scripts holds tests for the repository's shell scripts. It has
// no Go code of its own.
package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/hop-/goi"

// block is one coverage-profile line for a block of stmts statements in
// file, covered when hit.
func block(file string, line, stmts int, hit bool) string {
	count := "0"
	if hit {
		count = "1"
	}
	return file + ":" + strconv.Itoa(line) + ".1," + strconv.Itoa(line) + ".9 " + strconv.Itoa(stmts) + " " + count
}

// pkgAt returns profile lines for a package at covered/total statements,
// one statement per block.
func pkgAt(pkg string, covered, total int) []string {
	var out []string
	for i := range total {
		out = append(out, block(pkg+"/f.go", i+1, 1, i < covered))
	}
	return out
}

// runGate writes the profile lines to a file and runs coverage-gate.sh on
// it from the module root (the script runs "go list -m" there). It returns
// the exit code and the combined output.
func runGate(t *testing.T, lines []string, args ...string) (int, string) {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "cover.out")
	if err := os.WriteFile(profile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return runGateOn(t, profile, args...)
}

func runGateOn(t *testing.T, profile string, args ...string) (int, string) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{filepath.Join(root, "scripts", "coverage-gate.sh"), profile}, args...)...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, string(out)
	case errors.As(err, &exit):
		return exit.ExitCode(), string(out)
	default:
		t.Fatalf("running coverage-gate.sh: %v\n%s", err, out)
		return 0, ""
	}
}

// rowOf returns the fields of rel's row in the gate's table.
func rowOf(t *testing.T, out, rel string) []string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == rel {
			return f
		}
	}
	t.Fatalf("no row for %q in:\n%s", rel, out)
	return nil
}

// resultOf returns the result column of rel's row in the gate's table.
func resultOf(t *testing.T, out, rel string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 4 && f[0] == rel {
			return strings.Join(f[3:], " ")
		}
	}
	t.Fatalf("no row for %q in:\n%s", rel, out)
	return ""
}

func lines(groups ...[]string) []string {
	out := []string{"mode: atomic"}
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// F-013: a package below the floor fails the gate with exit 1; at the floor
// it passes.
func TestCoverageGateFloor(t *testing.T) {
	code, out := runGate(t, lines(pkgAt(module+"/internal/a", 79, 100), pkgAt(module+"/internal/b", 80, 100)))
	if code != 1 || !strings.Contains(out, "some packages are below 80%") {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	if got := resultOf(t, out, "internal/a"); got != "BELOW 80%" {
		t.Errorf("internal/a = %q, want BELOW 80%%:\n%s", got, out)
	}
	if got := resultOf(t, out, "internal/b"); got != "ok" {
		t.Errorf("internal/b = %q, want ok:\n%s", got, out)
	}

	code, out = runGate(t, lines(pkgAt(module+"/internal/b", 80, 100)))
	if code != 0 || !strings.Contains(out, "every package is at or above 80%") {
		t.Fatalf("exit %d, want 0 at exactly 80%%:\n%s", code, out)
	}

	// The floor argument overrides the default.
	if code, out := runGate(t, lines(pkgAt(module+"/internal/b", 80, 100)), "81"); code != 1 {
		t.Errorf("floor 81: exit %d, want 1:\n%s", code, out)
	}
}

// F-013: the generated api/goi/v1, examples/* and the main package are
// excluded however low they are; a package with no statements is skipped.
func TestCoverageGateExclusions(t *testing.T) {
	code, out := runGate(t, lines(
		pkgAt(module+"/api/goi/v1", 0, 10),
		pkgAt(module+"/examples/consumer", 0, 10),
		[]string{block(module+"/main.go", 1, 3, false)},
		[]string{block(module+"/internal/types/t.go", 1, 0, false)},
		pkgAt(module+"/internal/a", 9, 10),
	))
	if code != 0 {
		t.Fatalf("exit %d, want 0 with only excluded packages below the floor:\n%s", code, out)
	}
	for _, rel := range []string{"api/goi/v1", "examples/consumer", "."} {
		if got := resultOf(t, out, rel); got != "excluded" {
			t.Errorf("%s = %q, want excluded:\n%s", rel, got, out)
		}
	}
	if got := resultOf(t, out, "internal/types"); got != "skipped (no statements)" {
		t.Errorf("internal/types = %q, want skipped:\n%s", got, out)
	}
}

// F-007: "mode:" lines are skipped wherever they appear (concatenated
// profiles), a block listed twice counts once and is covered if any copy
// ran, and the module prefix is stripped as a literal string: a path that
// only matches the module path as a regex ("." as any character) keeps its
// full name.
func TestCoverageGateParsing(t *testing.T) {
	a := pkgAt(module+"/internal/a", 8, 10)
	again := pkgAt(module+"/internal/a", 10, 10) // the same blocks, all hit this time
	lookalike := pkgAt("githubXcom/hop-/goi/internal/z", 10, 10)
	code, out := runGate(t, lines(a, []string{"mode: atomic"}, again, lookalike))
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
	if row := rowOf(t, out, "internal/a"); len(row) < 3 || row[1] != "10" || row[2] != "100.0%" {
		t.Errorf("internal/a row = %q, want 10 statements at 100.0%%:\n%s", row, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && strings.HasPrefix(f[0], "mode") {
			t.Errorf("a mode: line was read as a block:\n%s", out)
		}
	}
	if got := resultOf(t, out, "githubXcom/hop-/goi/internal/z"); got != "ok" {
		t.Errorf("look-alike package = %q, want its full path kept:\n%s", got, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == "internal/z" {
			t.Errorf("the look-alike path was stripped as if it were in the module:\n%s", out)
		}
	}
}

// A missing profile, and a profile with no packages, exit 2.
func TestCoverageGateUsageErrors(t *testing.T) {
	if code, out := runGateOn(t, filepath.Join(t.TempDir(), "missing.out")); code != 2 || !strings.Contains(out, "not found") {
		t.Errorf("missing profile: exit %d, want 2:\n%s", code, out)
	}
	if code, out := runGate(t, []string{"mode: atomic"}); code != 2 || !strings.Contains(out, "no packages") {
		t.Errorf("empty profile: exit %d, want 2:\n%s", code, out)
	}
}

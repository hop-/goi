package sqlite_test

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// The generator's output passes TestCompatFixtures' check, so the first
// real fixture a release commits will be read the way this test reads it
// (spec §5.3).
func TestCompatGeneratedFixturePasses(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not on PATH")
	}
	fixture := filepath.Join(t.TempDir(), "v0.0.0-test")
	cmd := exec.Command(gobin, "run", "./compatgen", "-out", fixture, "-version", "v0.0.0-test")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compatgen: %v\n%s", err, out)
	}
	checkCompatFixture(t, fixture)
}

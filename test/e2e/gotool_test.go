package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// goTool picks the go command of the running toolchain (F-052): $GOROOT's
// bin/go when it exists, else runtime.GOROOT()'s, else "go" on PATH.
func TestGoTool(t *testing.T) {
	exe := "go"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}

	t.Run("GOROOT with a go binary", func(t *testing.T) {
		root := t.TempDir()
		bin := filepath.Join(root, "bin", exe)
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GOROOT", root)
		if got := goTool(); got != bin {
			t.Errorf("goTool() = %q, want %q", got, bin)
		}
	})

	t.Run("GOROOT without a go binary", func(t *testing.T) {
		t.Setenv("GOROOT", t.TempDir())
		if got := goTool(); got != "go" {
			t.Errorf("goTool() = %q, want the PATH fallback %q", got, "go")
		}
	})

	t.Run("no GOROOT", func(t *testing.T) {
		t.Setenv("GOROOT", "")
		//lint:ignore SA1019 the expected value is the test binary's own toolchain
		want := filepath.Join(runtime.GOROOT(), "bin", exe)
		if _, err := os.Stat(want); err != nil {
			t.Skipf("the build toolchain's go is not at %s: %v", want, err)
		}
		if got := goTool(); got != want {
			t.Errorf("goTool() = %q, want %q", got, want)
		}
	})
}

package rules

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeTree writes files (path relative to a new temp root → content) and
// returns the root.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const okTable = "| Rule | Subject | Tests |\n| --- | --- | --- |\n" +
	"| R-1 | One | `pkg/a`: `TestR1One` |\n" +
	"| R-2 | Two | `pkg/a`: `TestTwo`; `pkg/b`: `FuzzTwo` |\n"

const okTests = "package a\n\n// R-2 is checked here too.\nfunc TestR1One(t *testing.T) {}\n\nfunc TestTwo(t *testing.T) {} // R-2\n"

// The checker itself: each mismatch between TESTING.md and the tests is
// reported, and a consistent tree passes (AC-1).
func TestCheckRuleMap(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string // substrings, one per expected problem, in order
	}{
		{
			name: "consistent",
			files: map[string]string{
				"TESTING.md":          okTable,
				"pkg/a/a_test.go":     okTests,
				"pkg/b/b_test.go":     "package b\n\nfunc FuzzTwo(f *testing.F) {} // R-2\n",
				"pkg/c/other_test.go": "package c\n\n// ERR-3 and XR-1 and R-1x are not rule IDs.\nfunc TestOther(t *testing.T) {}\n",
			},
		},
		{
			name: "listed rule without a test",
			files: map[string]string{
				"TESTING.md":      okTable + "| R-3 | Three | `pkg/a`: `TestTwo` |\n",
				"pkg/a/a_test.go": okTests,
				"pkg/b/b_test.go": "package b\n\nfunc FuzzTwo(f *testing.F) {}\n",
			},
			want: []string{"R-3 is listed in TESTING.md but no test names it"},
		},
		{
			name: "named rule not listed",
			files: map[string]string{
				"TESTING.md":      okTable,
				"pkg/a/a_test.go": okTests + "\nfunc TestR5Five(t *testing.T) {}\n",
				"pkg/b/b_test.go": "package b\n\nfunc FuzzTwo(f *testing.F) {}\n",
			},
			want: []string{"R-5 is named in pkg/a/a_test.go but not listed"},
		},
		{
			name: "gap in the rule list",
			files: map[string]string{
				"TESTING.md":      okTable + "| R-4 | Four | `pkg/a`: `TestTwo` |\n",
				"pkg/a/a_test.go": okTests + "// R-4\n",
				"pkg/b/b_test.go": "package b\n\nfunc FuzzTwo(f *testing.F) {}\n",
			},
			want: []string{"gap before R-4 (want R-3)"},
		},
		{
			name: "table names a missing test",
			files: map[string]string{
				"TESTING.md":      okTable,
				"pkg/a/a_test.go": okTests,
			},
			want: []string{"names FuzzTwo in pkg/b, which has no such test function"},
		},
		{
			name: "table names a test in the wrong package",
			files: map[string]string{
				"TESTING.md":      okTable,
				"pkg/a/a_test.go": okTests + "\nfunc FuzzTwo(f *testing.F) {}\n",
			},
			want: []string{"names FuzzTwo in pkg/b, which has no such test function"},
		},
		{
			name: "no rule rows",
			files: map[string]string{
				"TESTING.md":      "# Testing\n",
				"pkg/a/a_test.go": okTests,
			},
			want: []string{"TESTING.md has no rule rows"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeTree(t, tt.files)
			got, err := checkRuleMap(root, filepath.Join(root, "TESTING.md"))
			if err != nil {
				t.Fatalf("checkRuleMap: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("problems = %q, want %d matching %q", got, len(tt.want), tt.want)
			}
			for i, w := range tt.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}

// Test names carry rule IDs too: TestR11… names R-11, TestR5R6R7… names
// all three, and a word like TestRetry names none.
func TestScanTestsNameRules(t *testing.T) {
	root := writeTree(t, map[string]string{
		"x/x_test.go": "package x\n\nfunc TestR11Wait(t *testing.T) {}\nfunc TestR5R6R7Match(t *testing.T) {}\nfunc TestRetry(t *testing.T) {}\nfunc helperR9() {}\n",
	})
	named, funcs, err := scanTests(root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for id := range named {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if want := []int{5, 6, 7, 11}; !slices.Equal(ids, want) {
		t.Errorf("named rules = %v, want %v", ids, want)
	}
	for _, f := range []string{"x.TestR11Wait", "x.TestR5R6R7Match", "x.TestRetry"} {
		if !funcs[f] {
			t.Errorf("funcs lacks %s: %v", f, funcs)
		}
	}
	if funcs["x.helperR9"] {
		t.Error("funcs holds a non-test function")
	}
}

// A malformed table is an error, not a silent pass: a duplicate row, or a
// tests cell that doesn't name its package.
func TestReadTableErrors(t *testing.T) {
	for name, table := range map[string]string{
		"duplicate row":   "| R-1 | One | `p`: `TestA` |\n| R-1 | Again | `p`: `TestA` |\n",
		"no package name": "| R-1 | One | `TestA` |\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := writeTree(t, map[string]string{"TESTING.md": table})
			if _, _, err := readTable(filepath.Join(root, "TESTING.md")); err == nil {
				t.Error("readTable = nil error, want one")
			}
		})
	}
}

// The scan skips this package, hidden directories and testdata, so their
// rule mentions don't count.
func TestScanTestsSkips(t *testing.T) {
	root := writeTree(t, map[string]string{
		"test/rules/r_test.go":     "package rules\n// R-1\n",
		".hidden/h_test.go":        "package h\n// R-2\n",
		"p/testdata/d_test.go":     "package d\n// R-3\n",
		"p/p_test.go":              "package p\n// R-4\n",
		"p/helper.go":              "package p\n// R-5\n",
		"p/testdata/README.md":     "R-6\n",
		"p/nested/q/q_test.go":     "package q\nfunc TestQ(t *testing.T) {}\n",
		"test/rules/sub/s_test.go": "package sub\n// R-7\n",
	})
	named, funcs, err := scanTests(root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for id := range named {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if want := []int{4, 7}; !slices.Equal(ids, want) {
		t.Errorf("named rules = %v, want %v", ids, want)
	}
	if !funcs["p/nested/q.TestQ"] {
		t.Errorf("funcs = %v, want p/nested/q.TestQ", funcs)
	}
}

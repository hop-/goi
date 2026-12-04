// Package rules checks the rule → test map in TESTING.md (AC-1): every
// spec rule listed there is named by at least one test, every rule a test
// names is listed, and every test the table names exists.
package rules

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var (
	// A rule ID: R-<n> not followed by another digit.
	ruleRef = regexp.MustCompile(`R-(\d+)\b`)
	// A table row of TESTING.md's map: | R-<n> | subject | tests |.
	tableRow = regexp.MustCompile(`^\| R-(\d+) \|[^|]*\|(.*)\|\s*$`)
	// A test, fuzz or benchmark name in backquotes in the tests column.
	tableTest = regexp.MustCompile("`((?:Test|Fuzz|Benchmark)\\w*)`")
	// A top-level test function declaration.
	testFunc = regexp.MustCompile(`(?m)^func ((?:Test|Fuzz|Benchmark)\w*)\(`)
)

// thisFile is skipped when scanning tests: its own comments and messages
// mention rule IDs without testing them.
const thisFile = "test/rules/rules_test.go"

func TestRuleMap(t *testing.T) {
	root := moduleRoot(t)
	listed, tableTests := readTable(t, filepath.Join(root, "TESTING.md"))
	if len(listed) == 0 {
		t.Fatal("TESTING.md has no rule rows (| R-<n> | … |)")
	}
	named, funcs := scanTests(t, root)

	// The listed IDs are the spec's: R-1 to R-<max>, without gaps.
	for i, id := range sortedKeys(listed) {
		if id != i+1 {
			t.Errorf("TESTING.md rule list has a gap or duplicate before R-%d (want R-%d)", id, i+1)
			break
		}
	}
	for _, id := range sortedKeys(listed) {
		if len(named[id]) == 0 {
			t.Errorf("R-%d is listed in TESTING.md but no _test.go file names it", id)
		}
	}
	for _, id := range sortedKeys(named) {
		if !listed[id] {
			t.Errorf("R-%d is named in %s but not listed in TESTING.md", id, strings.Join(named[id], ", "))
		}
	}
	for _, name := range tableTests {
		if !funcs[name] {
			t.Errorf("TESTING.md names %s, which is not a test function in the repository", name)
		}
	}
}

// moduleRoot walks up from the package directory to the directory with
// go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// readTable returns the rule IDs of TESTING.md's map rows and the test
// names in their tests column.
func readTable(t *testing.T, path string) (map[int]bool, []string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	listed := map[int]bool{}
	var tests []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := tableRow.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("TESTING.md: rule ID %q: %v", m[1], err)
		}
		if listed[id] {
			t.Errorf("TESTING.md lists R-%d twice", id)
		}
		listed[id] = true
		for _, tm := range tableTest.FindAllStringSubmatch(m[2], -1) {
			tests = append(tests, tm[1])
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return listed, tests
}

// scanTests reads every _test.go file under root and returns, per rule
// ID, the files that name it, and the set of test function names.
func scanTests(t *testing.T, root string) (map[int][]string, map[string]bool) {
	t.Helper()
	named := map[int][]string{}
	funcs := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == thisFile {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range testFunc.FindAllSubmatch(b, -1) {
			funcs[string(m[1])] = true
		}
		seen := map[int]bool{}
		for _, m := range ruleRef.FindAllSubmatch(b, -1) {
			id, err := strconv.Atoi(string(m[1]))
			if err != nil {
				return fmt.Errorf("%s: rule ID %q: %w", rel, m[1], err)
			}
			if !seen[id] {
				seen[id] = true
				named[id] = append(named[id], rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return named, funcs
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Package rules checks the rule → test map in TESTING.md (AC-1): every
// spec rule listed there is named by at least one test, every rule a test
// names is listed, and every test the table names exists in the package
// the table says.
//
// The scan counts any R-<n> word in a _test.go file (or a TestR<n> name)
// as naming that rule; it can't tell whether the test exercises the rule.
// The TESTING.md table, checked per package, is the real map: keep it
// curated, listing the tests that actually prove each rule.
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
	// A rule ID in a test file: R-<n> as a word of its own.
	ruleRef = regexp.MustCompile(`\bR-(\d+)\b`)
	// A table row of TESTING.md's map: | R-<n> | subject | tests |.
	tableRow = regexp.MustCompile(`^\| R-(\d+) \|[^|]*\|(.*)\|\s*$`)
	// One "`pkg`: `Name`, `Name`" group of the tests column.
	tableGroup = regexp.MustCompile("^`([^`]+)`:\\s*(.*)$")
	// A test, fuzz or benchmark name in backquotes.
	tableTest = regexp.MustCompile("`((?:Test|Fuzz|Benchmark)\\w*)`")
	// A top-level test function declaration.
	testFunc = regexp.MustCompile(`(?m)^func ((?:Test|Fuzz|Benchmark)\w*)\(`)
	// The rule IDs a test's name carries: TestR11…, TestR5R6R7….
	nameRules = regexp.MustCompile(`^(?:Test|Fuzz|Benchmark)((?:R\d+)+)`)
	nameRule  = regexp.MustCompile(`R(\d+)`)
)

// selfDir is skipped when scanning tests: this package's comments and
// fixtures mention rule IDs without testing them.
const selfDir = "test/rules"

func TestRuleMap(t *testing.T) {
	root := moduleRoot(t)
	problems, err := checkRuleMap(root, filepath.Join(root, "TESTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// tableRef is one test the table names, in the package it names.
type tableRef struct {
	rule int
	pkg  string
	name string
}

// checkRuleMap compares the map in testingMD with the _test.go files under
// root and returns every mismatch. An error means the check couldn't run.
func checkRuleMap(root, testingMD string) ([]string, error) {
	listed, refs, err := readTable(testingMD)
	if err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return []string{"TESTING.md has no rule rows (| R-<n> | … |)"}, nil
	}
	named, funcs, err := scanTests(root)
	if err != nil {
		return nil, err
	}

	var problems []string
	// The listed IDs are the spec's: R-1 to R-<max>, without gaps.
	for i, id := range sortedKeys(listed) {
		if id != i+1 {
			problems = append(problems, fmt.Sprintf("TESTING.md rule list has a gap before R-%d (want R-%d)", id, i+1))
			break
		}
	}
	for _, id := range sortedKeys(listed) {
		if len(named[id]) == 0 {
			problems = append(problems, fmt.Sprintf("R-%d is listed in TESTING.md but no test names it", id))
		}
	}
	for _, id := range sortedKeys(named) {
		if !listed[id] {
			problems = append(problems, fmt.Sprintf("R-%d is named in %s but not listed in TESTING.md", id, strings.Join(named[id], ", ")))
		}
	}
	for _, r := range refs {
		if !funcs[r.pkg+"."+r.name] {
			problems = append(problems, fmt.Sprintf("TESTING.md R-%d names %s in %s, which has no such test function", r.rule, r.name, r.pkg))
		}
	}
	return problems, nil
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

// readTable returns the rule IDs of the map's rows and the tests their
// tests column names, with their packages. A duplicate row or a tests
// group without a package is an error.
func readTable(path string) (map[int]bool, []tableRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	listed := map[int]bool{}
	var refs []tableRef
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := tableRow.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, nil, fmt.Errorf("%s: rule ID %q: %w", path, m[1], err)
		}
		if listed[id] {
			return nil, nil, fmt.Errorf("%s lists R-%d twice", path, id)
		}
		listed[id] = true
		for group := range strings.SplitSeq(m[2], ";") {
			group = strings.TrimSpace(group)
			if group == "" {
				continue
			}
			g := tableGroup.FindStringSubmatch(group)
			if g == nil {
				return nil, nil, fmt.Errorf("%s R-%d: tests %q are not in the form `pkg`: `Name`, …", path, id, group)
			}
			for _, tm := range tableTest.FindAllStringSubmatch(g[2], -1) {
				refs = append(refs, tableRef{rule: id, pkg: g[1], name: tm[1]})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	return listed, refs, nil
}

// scanTests reads every _test.go file under root and returns, per rule
// ID, the files that name it (in an R-n word or a TestR<n>… function
// name), and the set of test functions as "pkgdir.Name".
func scanTests(root string) (map[int][]string, map[string]bool, error) {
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
		if filepath.ToSlash(filepath.Dir(rel)) == selfDir {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen := map[int]bool{}
		add := func(text string) error {
			id, err := strconv.Atoi(text)
			if err != nil {
				return fmt.Errorf("%s: rule ID %q: %w", rel, text, err)
			}
			if !seen[id] {
				seen[id] = true
				named[id] = append(named[id], rel)
			}
			return nil
		}
		pkg := filepath.ToSlash(filepath.Dir(rel))
		for _, m := range testFunc.FindAllSubmatch(b, -1) {
			name := string(m[1])
			funcs[pkg+"."+name] = true
			if r := nameRules.FindStringSubmatch(name); r != nil {
				for _, n := range nameRule.FindAllStringSubmatch(r[1], -1) {
					if err := add(n[1]); err != nil {
						return err
					}
				}
			}
		}
		for _, m := range ruleRef.FindAllSubmatch(b, -1) {
			if err := add(string(m[1])); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return named, funcs, nil
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

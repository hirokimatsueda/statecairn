// Package envcheck checks that docs/operations/configuration.md lists
// exactly the STATECAIRN_* environment variables the code reads,
// so that a variable added to
// the code without the list, or one removed from the code but still
// listed, fails here.
package envcheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const root = "../.."

var envName = regexp.MustCompile(`^STATECAIRN_[A-Z0-9_]+$`)

// inCode returns the string literals of the Go files under the given
// directories, tests excluded, that are whole STATECAIRN_* names.
func inCode(t *testing.T, dirs ...string) []string {
	t.Helper()
	seen := map[string]bool{}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil && envName.MatchString(s) {
						seen[s] = true
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for n := range seen {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

var tableRow = regexp.MustCompile("(?m)^\\| `(STATECAIRN_[A-Z0-9_]+)` \\|")

// inDoc returns the names in the first column of the tables between the
// markers of docs/operations/configuration.md, failing on one listed
// twice.
func inDoc(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "docs", "operations", "configuration.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(data), "<!-- environment variables begin -->")
	section, _, ok2 := strings.Cut(rest, "<!-- environment variables end -->")
	if !ok || !ok2 {
		t.Fatal("configuration.md: the markers are missing")
	}
	var names []string
	for _, m := range tableRow.FindAllStringSubmatch(section, -1) {
		if slices.Contains(names, m[1]) {
			t.Errorf("configuration.md lists %s twice", m[1])
		}
		names = append(names, m[1])
	}
	slices.Sort(names)
	return names
}

func TestEnvironmentVariablesListed(t *testing.T) {
	code, doc := inCode(t, "cmd", "internal"), inDoc(t)
	if len(code) == 0 || len(doc) == 0 {
		t.Fatalf("found %d names in the code and %d in the list", len(code), len(doc))
	}
	for _, n := range code {
		if !slices.Contains(doc, n) {
			t.Errorf("%s is read by the code but not listed in docs/operations/configuration.md", n)
		}
	}
	for _, n := range doc {
		if !slices.Contains(code, n) {
			t.Errorf("%s is listed in docs/operations/configuration.md but not read by the code", n)
		}
	}
}

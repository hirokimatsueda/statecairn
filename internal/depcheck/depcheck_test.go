// Package depcheck checks that the Go modules the repository requires are
// the ones docs/about/dependencies.md lists.
// An update that brings in a new module, even an indirect one, is an
// addition under 's dependency rules, so it fails here until the
// owner approves it and the module is added to the list. Versions are not
// compared, so updates of listed modules pass.
package depcheck

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const root = "../.."

// required returns the module paths in the require directives of a
// go.mod file. Tool directives name packages, whose modules are required
// too, so they need no reading.
func required(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var mods []string
	inBlock := false
	s := bufio.NewScanner(f)
	for s.Scan() {
		line, _, _ := strings.Cut(s.Text(), "//")
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case inBlock && fields[0] == ")":
			inBlock = false
		case inBlock:
			mods = append(mods, fields[0])
		case fields[0] == "require" && len(fields) == 2 && fields[1] == "(":
			inBlock = true
		case fields[0] == "require" && len(fields) >= 3:
			mods = append(mods, fields[1])
		case fields[0] == "require":
			return nil, fmt.Errorf("%s: unexpected require line %q", path, s.Text())
		}
	}
	return mods, s.Err()
}

var listItem = regexp.MustCompile("^- `([^`]+)`")

// listed returns the modules listed between the markers
// "<!-- modules of NAME begin -->" and "<!-- modules of NAME end -->".
func listed(doc, name string) ([]string, error) {
	begin, end := "<!-- modules of "+name+" begin -->", "<!-- modules of "+name+" end -->"
	_, rest, ok := strings.Cut(doc, begin)
	if !ok {
		return nil, fmt.Errorf("no %q", begin)
	}
	section, _, ok := strings.Cut(rest, end)
	if !ok {
		return nil, fmt.Errorf("no %q", end)
	}
	var mods []string
	for _, line := range strings.Split(section, "\n") {
		if m := listItem.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			mods = append(mods, m[1])
		}
	}
	if len(mods) == 0 {
		return nil, fmt.Errorf("the list of %s is empty", name)
	}
	return mods, nil
}

func TestModulesAreListed(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, "docs", "about", "dependencies.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, name := range []string{"go.mod", "tools/go.mod"} {
		want, err := listed(doc, name)
		if err != nil {
			t.Fatalf("docs/about/dependencies.md: %v", err)
		}
		got, err := required(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			t.Fatalf("%s requires no module; is it read right?", name)
		}
		for _, m := range got {
			if !slices.Contains(want, m) {
				t.Errorf("%s requires %s, which docs/about/dependencies.md does not list. A new module, even an indirect one, needs approval first; record it there and add it to the list.", name, m)
			}
		}
		for _, m := range want {
			if !slices.Contains(got, m) {
				t.Logf("docs/about/dependencies.md lists %s for %s, which no longer requires it", m, name)
			}
		}
	}
}

func TestRequired(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "go.mod")
	src := "module example.com/m\n\ngo 1.27.0\n\nrequire example.com/a v1.0.0\n\nrequire (\n\texample.com/b v1.2.0 // indirect\n\n\t// a comment\n\texample.com/c v0.0.0-20240101000000-abcdef012345\n)\n\ntool example.com/b/cmd/x\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := required(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"example.com/a", "example.com/b", "example.com/c"}; !slices.Equal(got, want) {
		t.Errorf("required = %v, want %v", got, want)
	}
}

func TestListed(t *testing.T) {
	doc := "x\n<!-- modules of go.mod begin -->\n- `example.com/a`（note）\n- `example.com/b`\ntext\n<!-- modules of go.mod end -->\n- `example.com/outside`\n"
	got, err := listed(doc, "go.mod")
	if err != nil || !slices.Equal(got, []string{"example.com/a", "example.com/b"}) {
		t.Errorf("listed = %v, %v", got, err)
	}
	if _, err := listed(doc, "tools/go.mod"); err == nil {
		t.Error("a missing list is not an error")
	}
}

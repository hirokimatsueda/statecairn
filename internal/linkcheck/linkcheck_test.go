// Package linkcheck checks that references to the documents lead
// somewhere: the relative links of the Markdown files, and the paths
// under docs/ that code, manifests and scripts name. A reference
// followed by a section number (§6.3) must name a section that the
// document has. Links to other sites and heading anchors (#...) are not
// checked.
package linkcheck

import (
	"bytes"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const root = "../.."

// skipped are the files whose examples name documents that do not exist
// here: the ones kept private, and the made-up ones of this file.
var skipped = []string{
	"internal/publiccheck/publiccheck_test.go",
	"internal/linkcheck/linkcheck_test.go",
}

const section = `(?:\s*§([0-9]+(?:\.[0-9]+)*))?`

var (
	// link matches the target of an inline Markdown link or image, or of
	// an HTML src or href attribute.
	link = regexp.MustCompile(`(?:\]\(|(?:src|href)=")([^)"\s]+)[)"]` + section)

	// mention matches a document named from the top of the repository.
	// The character before it keeps out URLs and relative links.
	mention = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])(docs/[A-Za-z0-9_./-]+\.md)` + section)

	heading = regexp.MustCompile(`^#+ ([0-9]+(?:\.[0-9]+)*)[. ]`)
)

type ref struct {
	target  string // from the top of the repository
	section string // "" without one
}

// refs returns the references in one line of the file f.
func refs(f, line string) []ref {
	var rs []ref
	if strings.HasSuffix(f, ".md") {
		for _, m := range link.FindAllStringSubmatch(line, -1) {
			target, _, _ := strings.Cut(m[1], "#")
			if target == "" || strings.Contains(target, ":") {
				continue
			}
			rs = append(rs, ref{path.Join(path.Dir(f), target), m[2]})
		}
	}
	for _, m := range mention.FindAllStringSubmatch(line, -1) {
		rs = append(rs, ref{m[1], m[2]})
	}
	return rs
}

// sections returns the numbers of the numbered headings of a document.
func sections(doc string) map[string]bool {
	s := map[string]bool{}
	for line := range strings.Lines(doc) {
		if m := heading.FindStringSubmatch(line); m != nil {
			s[m[1]] = true
		}
	}
	return s
}

func TestReferences(t *testing.T) {
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	texts := map[string]string{}
	exists := map[string]bool{} // tracked files and their directories
	for f := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		for p := f; p != "."; p = path.Dir(p) {
			exists[p] = true
		}
		if !slices.Contains(skipped, f) && bytes.IndexByte(b, 0) < 0 {
			texts[f] = string(b)
		}
	}
	n := 0
	for f, text := range texts {
		line := 0
		for l := range strings.Lines(text) {
			line++
			for _, r := range refs(f, l) {
				n++
				if !exists[r.target] {
					t.Errorf("%s:%d: %s does not exist", f, line, r.target)
				} else if r.section != "" && !sections(texts[r.target])[r.section] {
					t.Errorf("%s:%d: %s has no section %s", f, line, r.target, r.section)
				}
			}
		}
	}
	if n == 0 {
		t.Error("found no references; are the files read right?")
	}
}

func TestRefs(t *testing.T) {
	for _, c := range []struct {
		file, line string
		want       []ref
	}{
		{"docs/a/x.md", "[y](../b/y.md) §6.3 と [z](z.md)", []ref{{"docs/b/y.md", "6.3"}, {"docs/a/z.md", ""}}},
		{"docs/a/x.md", "[y](y.md#top) [z](#here) [w](https://example.com/w.md)", []ref{{"docs/a/y.md", ""}}},
		{"README.md", `<img src="docs/images/i.png" alt="">`, []ref{{"docs/images/i.png", ""}}},
		{"cmd/m.go", "// (docs/a/x.md §2).", []ref{{"docs/a/x.md", "2"}}},
		{"cmd/m.go", "// https://example.com/docs/a/x.md [y](y.md)", nil},
	} {
		got := refs(c.file, c.line)
		if len(got) != len(c.want) {
			t.Errorf("refs(%q, %q) = %v, want %v", c.file, c.line, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("refs(%q, %q) = %v, want %v", c.file, c.line, got, c.want)
			}
		}
	}
}

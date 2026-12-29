// Package publiccheck checks that the files published in the public
// repository do not point to documents that are kept private: design
// notes, review records, the plan, the open questions, compatibility
// observations and CLAUDE.md. A comment or a document that names one of
// them would point readers of the public repository to something they
// cannot read.
package publiccheck

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const root = "../.."

// privatePaths are the tracked paths that are not published. A path that
// ends in "/" is a directory.
var privatePaths = []string{
	"docs/design/",
	"docs/reviews/",
	"docs/compat/",
	"docs/plan.md",
	"docs/open-questions.md",
	"CLAUDE.md",
}

// privateRef matches a reference to a private path, written from the top
// of the repository or relative to a file under docs/.
var privateRef = regexp.MustCompile(
	`docs/(design|reviews|compat)/|docs/(plan|open-questions)\.md|CLAUDE\.md` +
		`|(^|[^a-zA-Z0-9_./-])(\.\./)*(design|reviews|compat)/[a-z0-9-]+\.md` +
		`|(^|[^a-zA-Z0-9_-])(\.\./)*(plan|open-questions)\.md`)

// maxRefs is the number of lines that still point to private paths. It
// only goes down: each change that removes references lowers it, and it
// ends at 0.
const maxRefs = 0

// self is this file, which has to name the private paths.
const self = "internal/publiccheck/publiccheck_test.go"

// ignored is the one line that may name a private path: .gitignore keeps
// CLAUDE.md, which stays a local file, out of the published repository.
func ignored(f string, line []byte) bool {
	return f == ".gitignore" && strings.TrimSpace(string(line)) == "CLAUDE.md"
}

func published(t *testing.T) []string {
	t.Helper()
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	var files []string
	for f := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		if f == "" || f == self || isPrivate(f) {
			continue
		}
		files = append(files, f)
	}
	return files
}

func isPrivate(f string) bool {
	for _, p := range privatePaths {
		if strings.HasSuffix(p, "/") && strings.HasPrefix(f, p) || f == p {
			return true
		}
	}
	return false
}

func TestNoPrivateReferences(t *testing.T) {
	n := 0
	for _, f := range published(t) {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.IndexByte(b, 0) >= 0 {
			continue // binary
		}
		s := bufio.NewScanner(bytes.NewReader(b))
		s.Buffer(nil, 1<<20)
		for line := 1; s.Scan(); line++ {
			if privateRef.Match(s.Bytes()) && !ignored(f, s.Bytes()) {
				n++
				if maxRefs == 0 {
					t.Errorf("%s:%d points to a private document", f, line)
				}
			}
		}
		if err := s.Err(); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	switch {
	case n > maxRefs:
		t.Errorf("%d lines point to private documents, more than the %d allowed; run with -v and grep for the paths in privatePaths", n, maxRefs)
	case n < maxRefs:
		t.Errorf("%d lines point to private documents, fewer than maxRefs (%d); lower maxRefs to %d", n, maxRefs, n)
	}
}

func TestPrivateRefPattern(t *testing.T) {
	for _, s := range []string{
		"see docs/design/k3s.md",
		"(docs/reviews/phase-1.md)",
		"[メモ](design/k3s.md)",
		"[メモ](../design/k3s.md)",
		"docs/plan.md §1",
		"[計画](../plan.md)",
		"open-questions.md の Q-001",
		"CLAUDE.md の方針",
		"docs/compat/observations-2026-11-21.md",
	} {
		if !privateRef.MatchString(s) {
			t.Errorf("%q should match", s)
		}
	}
	for _, s := range []string{
		"docs/install/k3s.md",
		"deploy/release/build.sh",
		"terraform plan",
		"tfplan.md",
		"docs/reference/compat-matrix.md",
		"internal/compattest/testdata",
	} {
		if privateRef.MatchString(s) {
			t.Errorf("%q should not match", s)
		}
	}
}

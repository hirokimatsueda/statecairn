package pgpverify

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	self    = "github.com/hirokimatsueda/statecairn/internal/toolversions/pgpverify"
	goCrypt = "github.com/ProtonMail/go-crypto"
)

// TestDependencyBoundary keeps OpenPGP out of the API server and the
// runner (docs/about/dependencies.md): none of their
// packages may depend on go-crypto, even indirectly.
func TestDependencyBoundary(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal("the go command is needed to list dependencies:", err)
	}
	cmd := exec.Command(goBin, "list", "-deps",
		"github.com/hirokimatsueda/statecairn/internal/api",
		"github.com/hirokimatsueda/statecairn/internal/server",
		"github.com/hirokimatsueda/statecairn/internal/runs/...",
		"github.com/hirokimatsueda/statecairn/internal/runstate",
		"github.com/hirokimatsueda/statecairn/internal/toolversions",
		"github.com/hirokimatsueda/statecairn/cmd/statecairn-runner",
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, p := range strings.Fields(string(out)) {
		if p == goCrypt || strings.HasPrefix(p, goCrypt+"/") || p == self {
			t.Errorf("the API server or the runner depends on %s", p)
		}
	}
}

// TestOnlyTheCommandImports checks that only cmd/statecairn-api (its
// sync-tool-versions command) imports this package, and that go-crypto is
// imported only here.
func TestOnlyTheCommandImports(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	here, command := filepath.Join(root, "internal", "toolversions", "pgpverify"), filepath.Join(root, "cmd", "statecairn-api")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "testdata", "tools":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == self && dir != command {
				t.Errorf("%s imports %s", path, p)
			}
			if (p == goCrypt || strings.HasPrefix(p, goCrypt+"/")) && dir != here {
				t.Errorf("%s imports %s outside %s", path, p, self)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

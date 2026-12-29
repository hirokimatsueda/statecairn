package awsapi

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestSDKImportBoundary keeps aws-sdk-go-v2 inside this package
// (docs/about/dependencies.md): no other package may import it, and nothing may
// import the SDK's config package, whose default credential chain reads
// static access keys.
func TestSDKImportBoundary(t *testing.T) {
	root := filepath.Join("..", "..")
	self := filepath.Join(root, "internal", "awsapi")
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
		inSelf := filepath.Dir(path) == self
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == "github.com/aws/aws-sdk-go-v2/config" || strings.HasPrefix(p, "github.com/aws/aws-sdk-go-v2/config/") {
				t.Errorf("%s imports %s", path, p)
			}
			if strings.HasPrefix(p, "github.com/aws/") && !inSelf {
				t.Errorf("%s imports %s outside internal/awsapi", path, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

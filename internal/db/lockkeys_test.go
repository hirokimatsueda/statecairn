package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every advisory lock key of the module must differ from the others of its
// form: a key reused for another purpose makes the two purposes wait for,
// or skip, each other. The single-key (int64) and the two-key (int32
// class) forms are separate key spaces in Postgres, so each is checked on
// its own.
//
// A key is found by its declaration: a constant of type int64 or int32
// whose name ends in "LockKey" or "LockClass" (any case of the first
// letter), outside the tests.
func TestAdvisoryLockKeysUnique(t *testing.T) {
	root := filepath.Join("..", "..")
	type decl struct{ name, at string }
	seen := map[string]map[int64]decl{} // by type
	found := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (strings.HasPrefix(n, ".") || n == "testdata" || n == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, s := range g.Specs {
				v := s.(*ast.ValueSpec)
				typ, ok := v.Type.(*ast.Ident)
				if !ok || (typ.Name != "int64" && typ.Name != "int32") {
					continue
				}
				for i, n := range v.Names {
					lower := strings.ToLower(n.Name)
					if !strings.HasSuffix(lower, "lockkey") && !strings.HasSuffix(lower, "lockclass") {
						continue
					}
					lit, ok := v.Values[i].(*ast.BasicLit)
					if !ok {
						t.Errorf("%s: %s is not a literal", fset.Position(n.Pos()), n.Name)
						continue
					}
					key, err := strconv.ParseInt(lit.Value, 0, 64)
					if err != nil {
						t.Errorf("%s: %s: %v", fset.Position(n.Pos()), n.Name, err)
						continue
					}
					at := fset.Position(n.Pos()).String()
					if seen[typ.Name] == nil {
						seen[typ.Name] = map[int64]decl{}
					}
					if other, dup := seen[typ.Name][key]; dup {
						t.Errorf("%s: %s reuses %#x, the key of %s (%s)", at, n.Name, key, other.name, other.at)
					}
					seen[typ.Name][key] = decl{n.Name, at}
					found++
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// migrate, the queue's two, toolversions, check runs, drift checks;
	// createrate's and vcsrun's three classes.
	if found < 9 {
		t.Errorf("found %d advisory lock keys, fewer than the module has: is the search still right?", found)
	}
}

package lazyregexp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompilesOnFirstUse(t *testing.T) {
	inTest = false
	defer func() { inTest = true }()
	r := New(`^a(b+)$`)
	if r.rx != nil {
		t.Error("New compiled the pattern")
	}
	if r.String() != `^a(b+)$` || r.rx != nil {
		t.Error("String compiled the pattern")
	}
	if m := r.FindStringSubmatch("abb"); len(m) != 2 || m[1] != "bb" {
		t.Errorf("FindStringSubmatch = %q", m)
	}
	if r.rx == nil {
		t.Error("a match left the pattern uncompiled")
	}
}

func TestBadPatternPanicsInTests(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New accepted a bad pattern under go test")
		}
	}()
	New(`(`)
}

// TestPackagePatternsAreLazy keeps the server's patterns out of every
// command's start: a package-level regexp.MustCompile runs in each `loupe`
// process.
func TestPackagePatternsAreLazy(t *testing.T) {
	seen := 0
	for _, root := range []string{"../../internal", "../../cmd/loupe"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			seen++
			for _, decl := range f.Decls {
				if g, ok := decl.(*ast.GenDecl); !ok || g.Tok != token.VAR {
					continue
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.FuncLit:
						return false
					case *ast.SelectorExpr:
						if x, ok := n.X.(*ast.Ident); ok && x.Name == "regexp" && strings.Contains(n.Sel.Name, "Compile") {
							t.Errorf("%s: package-level regexp.%s, use lazyregexp.New", fset.Position(n.Pos()), n.Sel.Name)
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen < 100 {
		t.Errorf("read %d files, want the whole tree", seen)
	}
}

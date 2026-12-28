package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCloudProvidersPassADBBin(t *testing.T) {
	root := repoRoot(t)
	if probs := adbBinProblems(t, root); len(probs) > 0 {
		t.Fatalf("cloud providers must use the -adb binary loupe runs:\n%s", strings.Join(probs, "\n"))
	}
}

func TestADBBinCheckCatchesDroppedFlag(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Factory and Config from the Sauce Labs tree just before 43829d7:
	// Config.ADBBin existed, and the factory never passed cloudDeps.ADBBin.
	write("internal/target/saucelabs/saucelabs.go", `package saucelabs
type Config struct {
	ADBBin string
}
`)
	write("cmd/loupe/cloud_saucelabs.go", `package main
import "github.com/bmcreations/loupe/internal/target/saucelabs"
func init() {
	addCloudProvider("saucelabs", func(d cloudDeps) {
		_ = saucelabs.Config{
			Creds: d.Creds,
		}
	})
}
`)
	// BrowserStack before this change: Preflight looked up the literal "adb"
	// and Config had no ADBBin field.
	write("internal/target/browserstack/browserstack.go", `package browserstack
type Config struct {
	Creds string
}
func (d *Driver) Preflight() {
	d.lookPath("adb")
}
`)
	write("cmd/loupe/cloud_browserstack.go", `package main
import "github.com/bmcreations/loupe/internal/target/browserstack"
func init() {
	addCloudProvider("browserstack", func(d cloudDeps) {
		_ = browserstack.Config{Creds: d.Creds}
	})
}
`)
	probs := adbBinProblems(t, root)
	joined := strings.Join(probs, "\n")
	if !strings.Contains(joined, "Set ADBBin: d.ADBBin") {
		t.Fatalf("dropped factory flag was not reported:\n%s", joined)
	}
	if !strings.Contains(joined, "Config has no ADBBin field") {
		t.Fatalf("literal adb lookup without ADBBin was not reported:\n%s", joined)
	}
}

func TestADBBinCheckAcceptsPassedFlag(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/target/saucelabs/saucelabs.go", `package saucelabs
type Config struct {
	ADBBin string
}
func look() { lookPath("adb") }
`)
	write("cmd/loupe/cloud_saucelabs.go", `package main
import "github.com/bmcreations/loupe/internal/target/saucelabs"
func init() {
	addCloudProvider("saucelabs", func(d cloudDeps) {
		_ = saucelabs.Config{ADBBin: d.ADBBin}
	})
}
`)
	if probs := adbBinProblems(t, root); len(probs) != 0 {
		t.Fatalf("passed ADBBin was rejected:\n%s", strings.Join(probs, "\n"))
	}
}

func repoRoot(t *testing.T) string {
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
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

type providerADB struct {
	hasField bool
	lookups  []string
}

func adbBinProblems(t *testing.T, root string) []string {
	t.Helper()
	providers := map[string]*providerADB{}
	targetRoot := filepath.Join(root, "internal", "target")
	entries, err := os.ReadDir(targetRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info := &providerADB{}
		dir := filepath.Join(targetRoot, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.TypeSpec:
					st, ok := n.Type.(*ast.StructType)
					if !ok || n.Name.Name != "Config" || st.Fields == nil {
						return true
					}
					for _, field := range st.Fields.List {
						for _, id := range field.Names {
							if id.Name == "ADBBin" {
								info.hasField = true
							}
						}
					}
				case *ast.CallExpr:
					if !looksUpLiteralADB(n) {
						return true
					}
					info.lookups = append(info.lookups, fset.Position(n.Pos()).String())
				}
				return true
			})
		}
		providers["github.com/bmcreations/loupe/internal/target/"+e.Name()] = info
	}

	var probs []string
	for path, info := range providers {
		if len(info.lookups) > 0 && !info.hasField {
			for _, pos := range info.lookups {
				probs = append(probs, pos+": looks up the adb binary \"adb\" but Config has no ADBBin field. Add ADBBin and pass cloudDeps.ADBBin from the factory; empty means adb on PATH. ("+path+")")
			}
		}
	}

	cmdDir := filepath.Join(root, "cmd", "loupe")
	cmdFiles, err := os.ReadDir(cmdDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range cmdFiles {
		name := f.Name()
		if !strings.HasPrefix(name, "cloud_") || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(cmdDir, name)
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		imports := map[string]string{}
		for _, im := range file.Imports {
			p, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				continue
			}
			local := filepath.Base(p)
			if im.Name != nil {
				local = im.Name.Name
			}
			imports[local] = p
		}
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Config" {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			info := providers[imports[pkg.Name]]
			if info == nil || !info.hasField {
				return true
			}
			deps := cloudDepsParam(stack)
			if !passesADBBin(lit, deps) {
				probs = append(probs, fset.Position(lit.Pos()).String()+": factory builds "+pkg.Name+".Config, which has ADBBin, without passing cloudDeps.ADBBin. Set ADBBin: d.ADBBin so the provider uses the -adb flag.")
			}
			return true
		})
	}
	return probs
}

func looksUpLiteralADB(call *ast.CallExpr) bool {
	name := ""
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		name = fun.Name
	case *ast.SelectorExpr:
		name = fun.Sel.Name
	}
	switch name {
	case "LookPath", "lookPath", "FindADB", "Command", "CommandContext":
	default:
		return false
	}
	for _, arg := range call.Args {
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			continue
		}
		s, err := strconv.Unquote(lit.Value)
		if err == nil && s == "adb" {
			return true
		}
	}
	return false
}

func cloudDepsParam(stack []ast.Node) string {
	for i := len(stack) - 1; i >= 0; i-- {
		fn, ok := stack[i].(*ast.FuncLit)
		if !ok || fn.Type.Params == nil {
			continue
		}
		for _, field := range fn.Type.Params.List {
			id, ok := field.Type.(*ast.Ident)
			if !ok || id.Name != "cloudDeps" || len(field.Names) == 0 {
				continue
			}
			return field.Names[0].Name
		}
	}
	return ""
}

func passesADBBin(lit *ast.CompositeLit, deps string) bool {
	if deps == "" {
		return false
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "ADBBin" {
			continue
		}
		sel, ok := kv.Value.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ADBBin" {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == deps
	}
	return false
}

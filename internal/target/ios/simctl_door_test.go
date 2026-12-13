package ios

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// doorFile holds every simctl command; doorRaw are its names that run simctl
// without waking.
const doorFile = "simctl.go"

var doorRaw = []string{"simctl", "defaultSimctl", "simLaunchctl", "simctlLaunch", "xcrunSimctl"}

// simcapFiles may start the simcap helper.
var simcapFiles = []string{"siminput.go", "simclipboard.go", "simulator.go"}

// checkDoor reports each way the file name, holding src, reaches simctl or
// simcap around the door.
func checkDoor(name string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	imports := map[string]string{} // local name -> import path
	for _, im := range f.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		local := filepath.Base(path)
		if im.Name != nil {
			local = im.Name.Name
		}
		imports[local] = path
	}
	pkgFunc := func(e ast.Expr) string {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok || imports[x.Name] == "" {
			return ""
		}
		return imports[x.Name] + "." + sel.Sel.Name
	}
	var bad []string
	flag := func(n ast.Node, format string, args ...any) {
		bad = append(bad, fset.Position(n.Pos()).String()+": "+fmt.Sprintf(format, args...))
	}
	inDoor := name == doorFile
	mayRunSimcap := slices.Contains(simcapFiles, name)
	// binArg is the program argument of each call that starts a process.
	binArg := map[string]int{
		"os/exec.Command":        0,
		"os/exec.CommandContext": 1,
		"github.com/bmcreations/loupe/internal/target.StartStream": 3,
	}
	called := map[ast.Expr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			called[n.Fun] = true
			if i, ok := binArg[pkgFunc(n.Fun)]; ok && !mayRunSimcap && i < len(n.Args) {
				lit, ok := n.Args[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					flag(n, "%s runs a program named at run time", pkgFunc(n.Fun))
				} else if strings.Contains(lit.Value, "simcap") {
					flag(n, "%s runs simcap", pkgFunc(n.Fun))
				}
			}
		case *ast.SelectorExpr:
			switch p := pkgFunc(n); p {
			case "os/exec.Command", "os/exec.CommandContext":
				if !called[n] && !inDoor {
					flag(n, "%s used as a value", p)
				}
			case "os.StartProcess", "syscall.Exec", "syscall.ForkExec", "syscall.StartProcess":
				if !inDoor {
					flag(n, "%s starts a process around exec", p)
				}
			}
		case *ast.CompositeLit:
			if pkgFunc(n.Type) == "os/exec.Cmd" && !inDoor {
				flag(n, "exec.Cmd built by hand")
			}
		case *ast.BasicLit:
			if n.Kind != token.STRING || inDoor {
				break
			}
			v, err := strconv.Unquote(n.Value)
			if err != nil {
				break
			}
			if v == "simctl" || strings.Contains(v, "xcrun simctl") || strings.HasSuffix(v, "/simctl") {
				flag(n, "simctl command %q outside %s", v, doorFile)
			}
		case *ast.Ident:
			if !inDoor && slices.Contains(doorRaw, n.Name) {
				flag(n, "%s used outside %s, where it skips wake", n.Name, doorFile)
			}
		}
		return true
	})
	return bad, nil
}

// doorChecked is whether checkDoor covers the file name: the package's own
// code, not its tests, and not the physical iPhone's files, which use no
// simulator.
func doorChecked(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") && !strings.Contains(name, "iosdevice")
}

func TestSimctlDoorHoldsInPackage(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range names {
		if !doorChecked(name) {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		bad, err := checkDoor(name, src)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range bad {
			t.Error(b)
		}
		checked++
	}
	if checked < 30 {
		t.Fatalf("checked %d files; the glob missed the package", checked)
	}
}

// TestSimctlDoorCatchesBypasses feeds checkDoor code that goes around the
// door, and code that does not.
func TestSimctlDoorCatchesBypasses(t *testing.T) {
	const head = "package ios\nimport (\n\"context\"\n\"os\"\n\"os/exec\"\nx \"os/exec\"\n\"syscall\"\n\"github.com/bmcreations/loupe/internal/target\"\n)\n"
	cases := []struct {
		name, file, body string
		want             int
	}{
		{"direct exec", "a.go", `func f(ctx context.Context) { exec.CommandContext(ctx, "xcrun", "simctl", "boot", "u").Run() }`, 1},
		{"argv slice", "a.go", `var a = []string{"simctl", "spawn"}`, 1},
		{"one string", "a.go", `func f() { exec.Command("sh", "-c", "xcrun simctl boot u").Run() }`, 1},
		{"full path", "a.go", `func f() { exec.Command("/usr/bin/true", "/Applications/Xcode.app/x/simctl").Run() }`, 1},
		{"raw string", "a.go", "var a = `simctl`", 1},
		{"seam call", "a.go", `func f(ctx context.Context) { simctl(ctx, "boot", "u") }`, 1},
		{"launchctl seam", "a.go", `func f(ctx context.Context) { simLaunchctl(ctx, "u", "list") }`, 1},
		{"seam as value", "a.go", `var g = simctl`, 1},
		{"launch seam", "a.go", `func f(ctx context.Context) { simctlLaunch(ctx, nil, "launch") }`, 1},
		{"raw builder", "a.go", `func f(ctx context.Context) { xcrunSimctl(ctx, "boot", "u").Run() }`, 1},
		{"simcap literal", "a.go", `func f() { exec.Command("/x/simcap", "-caps").Run() }`, 1},
		{"program in a var", "a.go", `func f(bin string) { exec.Command(bin).Run() }`, 1},
		{"program in a var, ctx", "a.go", `func f(ctx context.Context, bin string) { exec.CommandContext(ctx, bin).Run() }`, 1},
		{"stream of a var", "a.go", `func f(ctx context.Context, bin string) { target.StartStream(ctx, "l", nil, bin) }`, 1},
		{"renamed import", "a.go", `func f(bin string) { x.Command(bin).Run() }`, 1},
		{"exec as value", "a.go", `var run = exec.Command`, 1},
		{"hand-built Cmd", "a.go", `var c = &exec.Cmd{Path: "/usr/bin/xcrun"}`, 1},
		{"StartProcess", "a.go", `func f() { os.StartProcess("/usr/bin/xcrun", nil, nil) }`, 1},
		{"syscall.Exec", "a.go", `func f() { syscall.Exec("/usr/bin/xcrun", nil, nil) }`, 1},

		{"door call", "a.go", `func f(ctx context.Context) { simctlOn(ctx, "u", "boot", "u"); simctlCmd(ctx, "u", "getenv", "u", "HOME").Output() }`, 0},
		{"list door", "a.go", `func f(ctx context.Context) { simctlList(ctx, "-j", "runtimes") }`, 0},
		{"message naming simctl", "a.go", `var e = "simctl shutdown: %v: %s"`, 0},
		{"comment naming simctl", "a.go", "// simctl(ctx, \"boot\") would skip wake\nvar n int", 0},
		{"other program", "a.go", `func f() { exec.Command("plutil", "-convert").Run() }`, 0},
		{"simcap where allowed", "siminput.go", `func f(bin string) { exec.Command(bin, "-caps").Run() }`, 0},
		{"simctl where allowed", doorFile, `func f(ctx context.Context) { exec.CommandContext(ctx, "xcrun", "simctl").Run(); simctl(ctx) }`, 0},
		{"simctl not allowed with simcap", "siminput.go", `var a = "simctl"`, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad, err := checkDoor(c.file, []byte(head+c.body))
			if err != nil {
				t.Fatal(err)
			}
			if len(bad) != c.want {
				t.Errorf("got %d findings, want %d: %q", len(bad), c.want, bad)
			}
		})
	}
	if doorChecked("simctl_door_test.go") || doorChecked("iosdeviceinput.go") || !doorChecked("simpush.go") {
		t.Error("doorChecked picks the wrong files")
	}
}

// TestSimctlDoorWakes checks that each guarded door calls wake and that the
// list doors never do.
func TestSimctlDoorWakes(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), doorFile, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	wakes := map[string]bool{}
	declared := map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "wake" {
						wakes[d.Name.Name] = true
					}
				}
				return true
			})
			declared[d.Name.Name] = true
		case *ast.GenDecl:
			for _, s := range d.Specs {
				if v, ok := s.(*ast.ValueSpec); ok {
					for _, n := range v.Names {
						declared[n.Name] = true
					}
				}
			}
		}
	}
	for _, name := range []string{"simctlCmd", "simctlArgv", "simctlOn", "launchctlOn", "simctlLaunchOn"} {
		if !wakes[name] {
			t.Errorf("%s does not call wake", name)
		}
	}
	for _, name := range []string{"simctlList", "simctlListSeam"} {
		if !declared[name] || wakes[name] {
			t.Errorf("%s must exist and must not wake", name)
		}
	}
	for _, name := range append([]string{"wake"}, doorRaw...) {
		if !declared[name] {
			t.Errorf("%s is not declared in %s", name, doorFile)
		}
	}
}

// TestSimctlDoorWakeError checks a failed wake comes back from every guarded
// door before simctl runs.
func TestSimctlDoorWakeError(t *testing.T) {
	errWake := errors.New("wake failed")
	defer func(w func(context.Context, string) error) { wake = w }(wake)
	wake = func(context.Context, string) error { return errWake }
	defer func(f func(context.Context, ...string) ([]byte, error)) { simctl = f }(simctl)
	ran := false
	simctl = func(context.Context, ...string) ([]byte, error) { ran = true; return nil, nil }

	ctx := context.Background()
	if _, err := simctlOn(ctx, "u", "boot", "u"); !errors.Is(err, errWake) {
		t.Errorf("simctlOn: %v", err)
	}
	if _, err := launchctlOn(ctx, "u", "list"); !errors.Is(err, errWake) {
		t.Errorf("launchctlOn: %v", err)
	}
	if _, err := simctlLaunchOn(ctx, "u", nil, "launch", "u", "b"); !errors.Is(err, errWake) {
		t.Errorf("simctlLaunchOn: %v", err)
	}
	if _, err := simctlArgv(ctx, "u", "spawn", "u", "log"); !errors.Is(err, errWake) {
		t.Errorf("simctlArgv: %v", err)
	}
	if _, err := simctlCmd(ctx, "u", "getenv", "u", "HOME").Output(); !errors.Is(err, errWake) {
		t.Errorf("simctlCmd: %v", err)
	}
	if ran {
		t.Error("simctl ran after wake failed")
	}
	if _, err := simctlListSeam(ctx, "-j", "devices"); err != nil || !ran {
		t.Errorf("simctlListSeam woke or failed: %v", err)
	}
}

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
				// env runs the first argument past its flags and VAR=value pairs.
				prog := true
				for j, a := range n.Args[i:] {
					lit, ok := a.(*ast.BasicLit)
					if simcap := ok && strings.Contains(lit.Value, "simcap"); simcap || !ok || lit.Kind != token.STRING {
						if simcap || prog {
							flag(n, "%s runs simcap or a program named at run time", pkgFunc(n.Fun))
						}
						break
					}
					v, _ := strconv.Unquote(lit.Value)
					prog = prog && (v == "env" || strings.HasSuffix(v, "/env") || j > 0 && (strings.Contains(v, "=") || strings.HasPrefix(v, "-")))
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
		{"simcap through sh", "a.go", `func f() { exec.Command("sh", "-c", "simcap -caps").Run() }`, 1},
		{"program in a var through env", "a.go", `func f(bin string) { exec.Command("/usr/bin/env", "A=1", bin).Run() }`, 1},
		{"other program, var args", "a.go", `func f(p string) { exec.Command("plutil", p).Run() }`, 0},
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

// doorRaw must name what simctl.go declares, or the checker guards nothing.
var _ = []any{simctl, defaultSimctl, simLaunchctl, simctlLaunch, xcrunSimctl}

// TestSimctlDoorWakeError checks a failed wake stops every guarded door before
// anything runs, and that the list and peek doors run without waking. A stub xcrun
// logs each run.
func TestSimctlDoorWakeError(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	t.Setenv("DOOR_RUNS", runs)
	stub := "#!/bin/sh\necho \"$@\" >> \"$DOOR_RUNS\"\necho listed\n"
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	errWake := errors.New("wake failed")
	var woke string
	defer func(w func(context.Context, string) error) { wake = w }(wake)
	wake = func(_ context.Context, udid string) error { woke = udid; return errWake }

	ctx := context.Background()
	guarded := map[string]func() error{
		"simctlOn":       func() error { _, err := simctlOn(ctx, "simctlOn", "boot", "u"); return err },
		"launchctlOn":    func() error { _, err := launchctlOn(ctx, "launchctlOn", "list"); return err },
		"simctlLaunchOn": func() error { _, err := simctlLaunchOn(ctx, "simctlLaunchOn", nil, "launch", "u", "b"); return err },
		"simctlArgv":     func() error { _, err := simctlArgv(ctx, "simctlArgv", "spawn", "u", "log"); return err },
		"simctlCmd":      func() error { return simctlCmd(ctx, "simctlCmd", "getenv", "u", "HOME").Run() },
	}
	for name, run := range guarded {
		woke = ""
		if err := run(); !errors.Is(err, errWake) || woke != name {
			t.Errorf("%s: got %v waking %q, want the wake error waking %q", name, err, woke, name)
		}
	}
	if _, err := os.Stat(runs); !os.IsNotExist(err) {
		t.Fatalf("xcrun ran after wake failed (stat: %v)", err)
	}
	woke = ""
	for name, list := range map[string]func(context.Context, ...string) ([]byte, error){"simctlList": simctlList, "simctlListSeam": simctlListSeam} {
		if out, err := list(ctx, "-j", "devices"); err != nil || strings.TrimSpace(string(out)) != "listed" {
			t.Errorf("%s with wake failing: %q, %v", name, out, err)
		}
	}
	// The peek door runs without waking: the hub check and boot-status
	// read must not count as a use.
	for name, peek := range map[string]func(context.Context, string) ([]byte, error){"simctlBootStatus": simctlBootStatus, "simctlHubFlag": simctlHubFlag} {
		if out, err := peek(ctx, "peek"); err != nil || strings.TrimSpace(string(out)) != "listed" || woke != "" {
			t.Errorf("%s with wake failing: %q, %v, woke %q", name, out, err, woke)
		}
	}
	if raw, _ := os.ReadFile(runs); !strings.HasPrefix(string(raw), "simctl list -j devices\nsimctl list -j devices\n") || !strings.Contains(string(raw), "simctl bootstatus peek\n") || !strings.Contains(string(raw), "simctl spawn peek notifyutil -g "+hubFlag+"\n") {
		t.Errorf("xcrun runs: %q", raw)
	}
}

package extmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGo puts an executable named go in a new directory and answers it.
func fakeGo(t *testing.T) (dir, goPath string) {
	t.Helper()
	dir = t.TempDir()
	goPath = filepath.Join(dir, "go")
	if err := os.WriteFile(goPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, goPath
}

func TestBuildRunsGoBuildInSrc(t *testing.T) {
	goDir, goPath := fakeGo(t)
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "liveswap")
	bin := filepath.Join(out, "liveswap-"+testSHA[:12])
	var got fakeCall
	run := func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
		got = fakeCall{Dir: dir, Env: env, Name: name, Args: args}
		return nil, os.WriteFile(args[2], []byte("binary"), 0o755)
	}
	if err := Build(context.Background(), run, []string{"PATH=" + goDir, "JAVA_HOME=/jdk"}, src, bin); err != nil {
		t.Fatal(err)
	}
	if got.Dir != src || got.Name != goPath {
		t.Fatalf("ran %q in %q, want %q in %q", got.Name, got.Dir, goPath, src)
	}
	if len(got.Args) != 4 || got.Args[0] != "build" || got.Args[1] != "-o" || !strings.HasPrefix(got.Args[2], bin+".tmp-") || got.Args[3] != "." {
		t.Fatalf("args %q, want build -o %s.tmp-<random> .", got.Args, bin)
	}
	if !slices.Contains(got.Env, "JAVA_HOME=/jdk") || !slices.Contains(got.Env, "PATH="+goDir) {
		t.Fatalf("go's env %q lacks the given variables", got.Env)
	}
	if b, err := os.ReadFile(bin); err != nil || string(b) != "binary" {
		t.Fatalf("bin = %q, %v", b, err)
	}
	assertOnly(t, out, filepath.Base(bin))
}

func TestBuildRenamesOnlyOnSuccess(t *testing.T) {
	goDir, _ := fakeGo(t)
	out := t.TempDir()
	bin := filepath.Join(out, "liveswap-"+testSHA[:12])
	run := func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
		if err := os.WriteFile(args[2], []byte("partial"), 0o755); err != nil {
			return nil, err
		}
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&b, "line %03d\n", i)
		}
		return []byte(b.String()), errors.New("exit status 1")
	}
	err := Build(context.Background(), run, []string{"PATH=" + goDir}, t.TempDir(), bin)
	if err == nil {
		t.Fatal("Build succeeded")
	}
	for _, want := range []string{"line 061", "line 100"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "line 060") {
		t.Errorf("error has more than the last 40 lines: %v", err)
	}
	assertOnly(t, out)
}

func TestBuildNamesMissingGo(t *testing.T) {
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	run := func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
		t.Fatal("ran without go")
		return nil, nil
	}
	err := Build(context.Background(), run, []string{"PATH=" + empty}, t.TempDir(), filepath.Join(t.TempDir(), "bin"))
	if err == nil || !strings.Contains(err.Error(), "go") {
		t.Fatalf("Build without go: %v", err)
	}
}

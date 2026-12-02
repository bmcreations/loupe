package extmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathsPerPort(t *testing.T) {
	c := t.TempDir()
	a, b := NewPaths(c, 18456), NewPaths(c, 18556)
	d := filepath.Join(c, "loupe", "ext", "18456", "liveswap")
	want := map[string]string{
		"Dir":  d,
		"Src":  filepath.Join(d, "src-"+testSHA[:12]),
		"Bin":  filepath.Join(d, "liveswap-"+testSHA[:12]),
		"Data": filepath.Join(d, "data"),
		"Log":  filepath.Join(d, "liveswap.log"),
		"PID":  filepath.Join(d, "liveswap.pid"),
	}
	paths := func(p Paths) map[string]string {
		return map[string]string{
			"Dir":  p.Dir("liveswap"),
			"Src":  p.Src("liveswap", testSHA),
			"Bin":  p.Bin("liveswap", testSHA),
			"Data": p.Data("liveswap"),
			"Log":  p.Log("liveswap"),
			"PID":  p.PID("liveswap"),
		}
	}
	got, other := paths(a), paths(b)
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
		if other[k] == got[k] || !strings.HasPrefix(other[k], filepath.Join(c, "loupe", "ext", "18556")+string(filepath.Separator)) {
			t.Errorf("%s for port 18556 = %q, not under its own port", k, other[k])
		}
	}
}

func TestPrune(t *testing.T) {
	p := NewPaths(t.TempDir(), 18456)
	name := "liveswap"
	aaa, bbb := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, dir := range []string{p.Src(name, aaa), p.Src(name, bbb), p.Data(name), p.Src(name, aaa) + ".tmp-1234"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(p.Src(name, aaa), "main.go"),
		filepath.Join(p.Data(name), "record.json"),
		p.Bin(name, aaa), p.Bin(name, bbb), p.Bin(name, aaa) + ".tmp-5678",
		p.Log(name), p.Log(name) + ".1", p.PID(name),
	} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := Prune(p, name, bbb); err != nil {
		t.Fatal(err)
	}
	assertOnly(t, p.Dir(name), "data", "liveswap-bbbbbbbbbbbb", "liveswap.log", "liveswap.log.1", "liveswap.pid", "src-bbbbbbbbbbbb")
	assertOnly(t, p.Data(name), "record.json")
}

func TestPruneMissingDirIsFine(t *testing.T) {
	if err := Prune(NewPaths(t.TempDir(), 18456), "liveswap", testSHA); err != nil {
		t.Fatal(err)
	}
}

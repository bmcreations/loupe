package extmgr

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := Store{Path: filepath.Join(dir, "managed-extensions.json")}
	in := []Entry{
		{Name: "liveswap", Official: true, Track: "pin", Ref: "v0.1.0", PinFrom: "remote", Commit: testSHA, Port: 18492, Env: map[string]string{"JAVA_HOME": "/jdk"}},
		{Name: "mine", URL: "https://example.com/me/mine", Track: "main", Ref: "main", Commit: testSHA, Port: 40000},
	}
	for range 2 {
		if err := s.Save(in); err != nil {
			t.Fatal(err)
		}
	}
	out, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("Load = %+v, want %+v", out, in)
	}
	fi, err := os.Stat(s.Path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("store mode %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	assertOnly(t, dir, "managed-extensions.json")
}

func TestStoreMissingFileIsEmpty(t *testing.T) {
	out, err := Store{Path: filepath.Join(t.TempDir(), "managed-extensions.json")}.Load()
	if err != nil || len(out) != 0 {
		t.Fatalf("Load = %+v, %v; want empty, nil", out, err)
	}
}

func TestStoreCorruptFileFails(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "managed-extensions.json")}
	if err := os.WriteFile(s.Path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil || !strings.Contains(err.Error(), s.Path) {
		t.Fatalf("Load of a corrupt store: %v", err)
	}
}

func TestFilterEnvRejectsOthers(t *testing.T) {
	_, err := FilterEnv(map[string]string{"PATH": "/bin", "HOME": "/home/me", "ZED": "z"})
	want := `env "HOME" is not accepted; only JAVA_HOME, ANDROID_HOME, ANDROID_SDK_ROOT, ANDROID_NDK_HOME and PATH are`
	if err == nil || err.Error() != want {
		t.Fatalf("FilterEnv: %v, want %q", err, want)
	}
	in := map[string]string{"PATH": "/bin", "JAVA_HOME": "/jdk", "ANDROID_HOME": "/sdk"}
	out, err := FilterEnv(in)
	if err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("FilterEnv(%v) = %v, %v", in, out, err)
	}
	if out, err := FilterEnv(nil); err != nil || len(out) != 0 {
		t.Fatalf("FilterEnv(nil) = %v, %v", out, err)
	}
}

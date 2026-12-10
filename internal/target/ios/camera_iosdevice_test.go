package ios

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func TestParseIdentities(t *testing.T) {
	// `security find-identity -v -p codesigning`, shortened. An identity in
	// two keychains is listed twice.
	out := `  1) F91AF5852254D4F431DE0ED4147F3C2313E76855 "Apple Development: Jane Doe (ABCDE12345)"
  2) 1111111111111111111111111111111111111111 "Developer ID Application: Jane Doe (2X56L589EV)"
  3) A8FE56FC3881C00F8A78371E77E27E946A1B4CC4 "Apple Development: jane@example.com (FGHIJ67890)"
  4) F91AF5852254D4F431DE0ED4147F3C2313E76855 "Apple Development: Jane Doe (ABCDE12345)"
     4 valid identities found
`
	got := parseIdentities(out)
	want := []string{"F91AF5852254D4F431DE0ED4147F3C2313E76855", "A8FE56FC3881C00F8A78371E77E27E946A1B4CC4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestHomeRE(t *testing.T) {
	// dyld's DYLD_PRINT_ENV output on the console, on an iPhone 16 Pro.
	l := "dyld[6204]: HOME=/private/var/mobile/Containers/Data/Application/241849D5-52D7-44AB-A9CF-F469C0A4FB65"
	m := homeRE.FindStringSubmatch(l)
	if m == nil || m[1] != "/private/var/mobile/Containers/Data/Application/241849D5-52D7-44AB-A9CF-F469C0A4FB65" {
		t.Fatalf("got %v", m)
	}
	if homeRE.MatchString("dyld[6204]: CFFIXED_USER_HOME=/private/var/x") {
		t.Fatal("matched CFFIXED_USER_HOME")
	}
}

func TestLaunchPid(t *testing.T) {
	// `devicectl device process launch -j`, devicectl 651.
	raw := []byte(`{"result":{"deviceIdentifier":"B28880B7","process":{"executable":"file:///private/var/containers/Bundle/Application/X/CamTest.app/CamTest","processIdentifier":6328}}}`)
	if got := launchPid(raw); got != 6328 {
		t.Fatalf("got %d", got)
	}
	if got := launchPid([]byte("not json")); got != 0 {
		t.Fatalf("got %d for junk", got)
	}
}

func TestParseRunningPids(t *testing.T) {
	raw := []byte(`{"result":{"deviceIdentifier":"B2","runningProcesses":[{"executable":"file:///sbin/launchd","processIdentifier":1},{"processIdentifier":6297}]}}`)
	got := parseRunningPids(raw)
	if !got[1] || !got[6297] || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

// A keychain with nothing to sign for a team is the request's to fix
// (ErrNoTeam, a 400 or noCameraShim); a codesign that fails is this Mac's
// (ErrCameraShim, a 502).
func TestSignPhoneShims(t *testing.T) {
	oldSign, oldTeam := codesignSign, codesignTeam
	t.Cleanup(func() { codesignSign, codesignTeam = oldSign, oldTeam })
	lib := filepath.Join(t.TempDir(), "loupecam.dylib")
	os.WriteFile(lib, []byte("shim"), 0o644)
	teams := map[string]string{} // identity's first 8 → team
	failSign := ""
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		if id == failSign {
			return []byte("errSecInternalComponent"), errors.New("exit status 1")
		}
		return nil, os.WriteFile(path, []byte("signed by "+id), 0o644)
	}
	codesignTeam = func(_ context.Context, path string) string {
		b, _ := os.ReadFile(path)
		return teams[strings.TrimPrefix(string(b), "signed by ")]
	}
	a, b := "AAAAAAAA1111", "BBBBBBBB2222"

	if _, err := signPhoneShims(t.Context(), lib, nil); !errors.Is(err, ErrNoTeam) || errors.Is(err, target.ErrCameraShim) {
		t.Errorf("no identities: %v", err)
	} else if strings.Contains(err.Error(), "camera") || strings.Contains(err.Error(), "signed the app") {
		t.Errorf("no identities says %q", err)
	}
	if _, err := signPhoneShims(t.Context(), lib, []string{a}); !errors.Is(err, ErrNoTeam) {
		t.Errorf("no team: %v", err)
	}

	teams[a], teams[b] = "TEAMA00000", "TEAMA00000"
	got, err := signPhoneShims(t.Context(), lib, []string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.teams) != 1 || got.ids["TEAMA00000"] != a {
		t.Errorf("one team twice: %+v", got)
	}

	failSign = b
	_, err = signPhoneShims(t.Context(), lib, []string{a, b})
	if !errors.Is(err, target.ErrCameraShim) || errors.Is(err, ErrNoTeam) {
		t.Errorf("codesign fails: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), b[:8]) || !strings.Contains(err.Error(), "errSecInternalComponent") {
		t.Errorf("codesign fails: %v, want the identity and codesign's output", err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(lib), "signing-*"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	if _, err := os.Stat(strings.TrimSuffix(lib, ".dylib") + "-" + b[:8] + ".dylib"); err == nil {
		t.Error("a copy exists for the identity that failed to sign")
	}
}

// An identity listed twice is signed once, and a second identity for a kept
// team removes only its own temporary file: every copy returned exists and
// holds its own identity's signature.
func TestSignPhoneShimsRepeatedIdentity(t *testing.T) {
	oldSign, oldTeam := codesignSign, codesignTeam
	t.Cleanup(func() { codesignSign, codesignTeam = oldSign, oldTeam })
	lib := filepath.Join(t.TempDir(), "loupecam.dylib")
	os.WriteFile(lib, []byte("shim"), 0o644)
	a, b := "AAAAAAAA1111", "BBBBBBBB2222"
	teams := map[string]string{a: "TEAMA00000", b: "TEAMB00000"}
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		return nil, os.WriteFile(path, []byte("signed by "+id), 0o644)
	}
	codesignTeam = func(_ context.Context, path string) string {
		raw, _ := os.ReadFile(path)
		return teams[strings.TrimPrefix(string(raw), "signed by ")]
	}
	check := func(ids []string, wantTeams int) {
		t.Helper()
		got, err := signPhoneShims(t.Context(), lib, ids)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.teams) != wantTeams {
			t.Fatalf("ids %v: teams %v", ids, got.teams)
		}
		for team, f := range got.teams {
			raw, err := os.ReadFile(f)
			if err != nil || string(raw) != "signed by "+got.ids[team] {
				t.Errorf("ids %v: copy for %s: %q, %v", ids, team, raw, err)
			}
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(lib), "signing-*")); len(left) != 0 {
			t.Errorf("temporary files left: %v", left)
		}
	}
	check([]string{a, a, b}, 2)
	check([]string{a, a}, 1)
}

// A signed copy that is gone from the cache is signed again on the next
// call, and copies that are all there are not.
func TestPhoneShimsResignWhenACopyIsGone(t *testing.T) {
	oldSign, oldTeam, oldList := codesignSign, codesignTeam, listIdentities
	reset := func() {
		phoneShimMu.Lock()
		phoneShimAt = phoneShims{}
		phoneShimMu.Unlock()
	}
	t.Cleanup(func() {
		codesignSign, codesignTeam, listIdentities = oldSign, oldTeam, oldList
		reset()
	})
	reset()
	lib := filepath.Join(t.TempDir(), "loupecam.dylib")
	os.WriteFile(lib, []byte("shim"), 0o644)
	a, b := strings.Repeat("A", 40), strings.Repeat("B", 40)
	teams := map[string]string{a: "TEAMA00000", b: "TEAMB00000"}
	signs := 0
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		signs++
		return nil, os.WriteFile(path, []byte("signed by "+id), 0o644)
	}
	codesignTeam = func(_ context.Context, path string) string {
		raw, _ := os.ReadFile(path)
		return teams[strings.TrimPrefix(string(raw), "signed by ")]
	}
	listIdentities = func(context.Context) ([]string, error) { return []string{a, b}, nil }

	first, err := phoneShimsSigned(t.Context(), lib)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := phoneShimsSigned(t.Context(), lib); err != nil || signs != 2 {
		t.Fatalf("nothing removed: %d signs, %v", signs, err)
	}
	if err := os.Remove(first.teams["TEAMB00000"]); err != nil {
		t.Fatal(err)
	}
	got, err := phoneShimsSigned(t.Context(), lib)
	if err != nil {
		t.Fatal(err)
	}
	if signs != 4 {
		t.Errorf("%d signs after a copy was removed, want 4", signs)
	}
	for team, f := range got.teams {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("copy for %s: %v", team, err)
		}
	}
}

// A source missing on this Mac fails before devicectl runs, with its own
// words and not fs.ErrNotExist (which callers read as a file missing on the
// phone).
func TestCopyToAppMissingSource(t *testing.T) {
	d, f := newFakePhone(t)
	src := filepath.Join(t.TempDir(), "gone.dylib")
	err := d.copyToApp(t.Context(), bundle, src, "Library/gone.dylib")
	if err == nil || !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), "is missing") {
		t.Fatalf("err = %v", err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err %v wraps fs.ErrNotExist", err)
	}
	if len(f.copies) != 0 {
		t.Errorf("devicectl ran copies to %v", f.copies)
	}
}

// The signed copies are reused while the keychain lists the same identities
// and signed again when the list changes, without a restart: a renewed
// certificate replaces the old one, and an identity added for another team
// adds its copy.
func TestPhoneShimsFollowTheKeychain(t *testing.T) {
	oldSign, oldTeam, oldList := codesignSign, codesignTeam, listIdentities
	t.Cleanup(func() {
		codesignSign, codesignTeam, listIdentities = oldSign, oldTeam, oldList
		phoneShimMu.Lock()
		phoneShimAt = phoneShims{}
		phoneShimMu.Unlock()
	})
	lib := filepath.Join(t.TempDir(), "loupecam.dylib")
	os.WriteFile(lib, []byte("shim"), 0o644)
	a, renewed, b := strings.Repeat("A", 40), strings.Repeat("C", 40), strings.Repeat("B", 40)
	teams := map[string]string{a: "TEAMA00000", renewed: "TEAMA00000", b: "TEAMB00000"}
	signs := 0
	codesignSign = func(_ context.Context, id, path string) ([]byte, error) {
		signs++
		return nil, os.WriteFile(path, []byte("signed by "+id), 0o644)
	}
	codesignTeam = func(_ context.Context, path string) string {
		b, _ := os.ReadFile(path)
		return teams[strings.TrimPrefix(string(b), "signed by ")]
	}
	listed := []string{a}
	listIdentities = func(context.Context) ([]string, error) { return listed, nil }

	first, err := phoneShimsSigned(t.Context(), lib)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := phoneShimsSigned(t.Context(), lib); err != nil || again.key != first.key || signs != 1 {
		t.Errorf("same keychain: signed %d times, key %q then %q, %v", signs, first.key, again.key, err)
	}

	listed = []string{renewed}
	got, err := phoneShimsSigned(t.Context(), lib)
	if err != nil || got.ids["TEAMA00000"] != renewed || got.key == first.key {
		t.Errorf("renewed certificate: %+v, %v", got, err)
	}

	listed = []string{renewed, b}
	got, err = phoneShimsSigned(t.Context(), lib)
	if err != nil || got.ids["TEAMB00000"] != b || len(got.teams) != 2 {
		t.Errorf("identity added for another team: %+v, %v", got, err)
	}

	// No identity at all is ErrNoTeam and keeps nothing stale for later.
	listed = nil
	if _, err := phoneShimsSigned(t.Context(), lib); !errors.Is(err, ErrNoTeam) {
		t.Errorf("empty keychain: %v", err)
	}
}

package ios

import (
	"context"
	"errors"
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
	if _, err := signPhoneShims(t.Context(), lib, []string{a, b}); !errors.Is(err, target.ErrCameraShim) || errors.Is(err, ErrNoTeam) {
		t.Errorf("codesign fails: %v", err)
	}
}

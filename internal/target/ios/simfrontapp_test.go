package ios

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const settingsFront = `ok {"pid":321,"name":"Preferences","ordinary":true}`

// frontSimulator records capability probes as well as input commands. Each
// call reads the current replies so a prompt can appear between inputs.
func frontSimulator(t *testing.T, caps, front string) (*Simulator, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "simcap")
	const script = `#!/bin/sh
cd "$(dirname "$0")" || exit 1
if [ "$1" = -caps ]; then
  echo caps >> commands
  cat caps
  exit
fi
while read -r line; do
  if [ "$line" = route ]; then echo "ok hub"; continue; fi
  echo "$line" >> commands
  case "$line" in
    size) echo "ok 1206 2622" ;;
    frontapp|ui) cat "$line" ;;
    *) echo "err unexpected command" ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	frontReply(t, dir, "caps", caps)
	frontReply(t, dir, "frontapp", front)
	frontReply(t, dir, "ui", `ok {"role":"AXApplication","label":"Settings","frame":[0,0,402,874]}`)
	newFakeProcs(t, twoSims()...)
	s := NewSimulator(SimInfo{UDID: udidA, State: "Booted", Runtime: t.Name()}, bin)
	t.Cleanup(s.input().close)
	no := false
	s.hitCap = &no
	return s, dir
}

func frontReply(t *testing.T, dir, name, reply string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(reply+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindPromptChecksFrontAppOnEveryInput(t *testing.T) {
	installPromptCatalogue(t)
	s, dir := frontSimulator(t, "input\nfrontapp", settingsFront)
	for _, reply := range []string{
		settingsFront,
		`ok {"pid":323,"name":"My App","ordinary":true}`,
	} {
		frontReply(t, dir, "frontapp", reply)
		if p, err := s.FindPrompt(t.Context()); p != nil || err != nil {
			t.Fatalf("%q: %v, %v", reply, p, err)
		}
	}
	// The prompt appears between inputs, with no intervening inspection.
	frontReply(t, dir, "frontapp", `ok {"pid":123,"name":"SpringBoard","ordinary":false}`)
	frontReply(t, dir, "ui", contactsAlert)
	if p, err := s.FindPrompt(t.Context()); err != nil || p == nil || p.Permission != "contacts" {
		t.Fatalf("new prompt = %v, %v", p, err)
	}
	// During dismissal AX can name the app before its tree has returned.
	frontReply(t, dir, "frontapp", settingsFront)
	if p, err := s.FindPrompt(t.Context()); err != nil || p == nil || p.Permission != "contacts" {
		t.Fatalf("leaving prompt = %v, %v", p, err)
	}
	want := []string{"caps", "frontapp", "frontapp", "frontapp", "size", "ui", "size", "ui"}
	if got := commands(t, filepath.Join(dir, "commands")); !slices.Equal(got, want) {
		t.Fatalf("commands %v, want %v", got, want)
	}
}

func TestFindPromptFallsBackToTree(t *testing.T) {
	for name, reply := range map[string]string{
		"older helper":           settingsFront,
		"read failure":           "err no frontmost application",
		"no pid":                 `ok {"name":"Preferences","ordinary":true}`,
		"invalid pid":            `ok {"pid":-1,"name":"Preferences","ordinary":true}`,
		"no name":                `ok {"pid":23,"ordinary":true}`,
		"missing classification": `ok {"pid":23,"name":"Preferences"}`,
		"unknown sheet":          `ok {"pid":23,"name":"NewAlert","ordinary":false}`,
		"contacts":               `ok {"pid":23,"name":"LimitedAccessPromptView","ordinary":true}`,
		"SpringBoard":            `ok {"pid":23,"name":"SpringBoard","ordinary":true}`,
		"notifications":          `ok {"pid":23,"name":"UserNotificationCenter","ordinary":true}`,
		"system alert":           `ok {"pid":23,"name":"CoreServicesUIAgent","ordinary":true}`,
		"path as name":           `ok {"pid":23,"name":"/Applications/Preferences.app/Preferences","ordinary":true}`,
		"malformed":              "ok 123",
	} {
		t.Run(name, func(t *testing.T) {
			caps := "frontapp"
			want := []string{"caps", "frontapp", "size", "ui"}
			if name == "older helper" {
				caps = "input\nui"
				want = []string{"caps", "size", "ui"}
			}
			s, dir := frontSimulator(t, caps, reply)
			if p, err := s.FindPrompt(t.Context()); p != nil || err != nil {
				t.Fatalf("%v, %v", p, err)
			}
			if got := commands(t, filepath.Join(dir, "commands")); !slices.Equal(got, want) {
				t.Fatalf("commands %v, want %v", got, want)
			}
		})
	}
}

func TestFrontAppRetriesFailedCapabilityProbe(t *testing.T) {
	s, _ := frontSimulator(t, "frontapp", settingsFront)
	in := s.input()
	bin := in.bin
	in.bin = filepath.Join(t.TempDir(), "missing")
	if in.canFrontApp(t.Context()) {
		t.Fatal("unavailable helper reported frontapp")
	}
	in.bin = bin
	if !in.canFrontApp(t.Context()) {
		t.Fatal("failed probe cached as an older helper")
	}
}

func TestFrontAppUsesAXReadGuards(t *testing.T) {
	if !isAXRead("frontapp") || !(&simInput{}).isRead("frontapp") {
		t.Fatal("frontapp must wait for AX and respect read cancellation")
	}
	if (&simInput{mode: "-phone-input"}).isRead("frontapp") {
		t.Fatal("frontapp is simulator only")
	}
}

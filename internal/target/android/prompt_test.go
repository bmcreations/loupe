package android

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

func promptFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata/prompts", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// promptStringsOut is what promptStringsScript printed on an API 36 emulator,
// cut to a few lines, with one group the controller does not have.
const promptStringsOut = `permgrouprequest_contacts=Allow <b>%1$s</b> to access your contacts?
permgrouprequest_location=Allow <b>%1$s</b> to access this device’s location?
permgrouprequest_coarselocation=Allow <b>%1$s</b> to access this device’s approximate location?
permgrouprequest_notifications=Allow <b>%1$s</b> to send you notifications?
permgroupupgraderequest_sms=
permgroupupgraderequest_camera=Change camera access for <b>%1$s</b>?
`

func TestPromptInCapturedTrees(t *testing.T) {
	for _, c := range []struct {
		tree, permission, message string
		choices                   []string
	}{
		{"contacts", "contacts", "Allow PromptDroid to access your contacts?", []string{"allow", "deny"}},
		{"notifications", "notifications", "Allow PromptDroid to send you notifications?", []string{"allow", "deny"}},
		// The Precise and Approximate radios are not answers.
		{"location", "location", "Allow PromptDroid to access this device’s location?", []string{"allowWhileUsing", "allowOnce", "deny"}},
	} {
		var root target.Node
		if err := json.Unmarshal(promptFile(t, c.tree+".json"), &root); err != nil {
			t.Fatal(err)
		}
		p := promptInTree(&root)
		if p == nil {
			t.Errorf("%s: no prompt found", c.tree)
			continue
		}
		if p.Message != c.message || !reflect.DeepEqual(p.ChoiceNames(), c.choices) {
			t.Errorf("%s: got %q %q", c.tree, p.Message, p.ChoiceNames())
		}
		if got := matchQuestion(parsePromptStrings(promptStringsOut), p.Message); got != c.permission {
			t.Errorf("%s: permission %q", c.tree, got)
		}
	}
}

func TestPromptInTreeIgnoresAnAppsOwnIDs(t *testing.T) {
	root := &target.Node{Children: []*target.Node{
		{ID: "com.example:id/permission_message", Text: "Allow this?"},
		{ID: "com.example:id/permission_allow_button", Text: "Allow", Clickable: true},
	}}
	if p := promptInTree(root); p != nil {
		t.Errorf("an app's dialog read as %+v", p)
	}
}

func TestPromptFocusAndCaller(t *testing.T) {
	window := string(promptFile(t, "dumpsys-window-displays.txt"))
	if !promptFocused(window) {
		t.Error("the prompt's window was not found")
	}
	// The activity's name stays elsewhere in the dump after focus moves on.
	other := strings.Replace(window, "mCurrentFocus=Window{67b5d62 u0 com.google.android.permissioncontroller/com.android.permissioncontroller.permission.ui.GrantPermissionsActivity}",
		"mCurrentFocus=Window{1 u0 com.example/com.example.MainActivity}", 1)
	if other == window || promptFocused(other) {
		t.Error("an app's window read as the prompt")
	}
	if got := promptCaller(string(promptFile(t, "dumpsys-activities.txt"))); got != "dev.bmcreations.promptdroid" {
		t.Errorf("caller %q", got)
	}
	raw, err := os.ReadFile("testdata/dumpsys-activities.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := promptCaller(string(raw)); got != "" {
		t.Errorf("caller %q with no prompt up", got)
	}
}

func TestPromptStringsAreReadOncePerLanguage(t *testing.T) {
	var s promptStrings
	reads := 0
	read := func() (string, error) { reads++; return promptStringsOut, nil }
	for range 3 {
		if got := s.permission("Allow Notes to access your contacts?", read); got != "contacts" {
			t.Fatalf("permission %q", got)
		}
	}
	for range 3 {
		if got := s.permission("Darf Notes auf deine Kontakte zugreifen?", read); got != target.PromptUnknown {
			t.Fatalf("permission %q", got)
		}
	}
	if reads != 1 {
		t.Errorf("%d reads, want 1: a message with no name must not read again at once", reads)
	}
	s.readAt = s.readAt.Add(-promptStringsEvery)
	german := func() (string, error) {
		return "permgrouprequest_contacts=Darf <b>%1$s</b> auf deine Kontakte zugreifen?\n", nil
	}
	if got := s.permission("Darf Notes auf deine Kontakte zugreifen?", german); got != "contacts" {
		t.Errorf("after the language changed: %q", got)
	}
	var failed promptStrings
	if got := failed.permission("x", func() (string, error) { return "", errors.New("offline") }); got != target.PromptUnknown {
		t.Errorf("a failed read gives %q", got)
	}
}

func TestAPhysicalPhonesPromptIsRead(t *testing.T) {
	d := NewDevice(ADB{Path: "/nonexistent"}, DeviceInfo{Serial: "phone", State: "device"}, "", "")
	if d.Kind() != target.KindDevice {
		t.Fatalf("kind %q", d.Kind())
	}
	ui := &target.UI{Root: &target.Node{Children: []*target.Node{
		{ID: controllerIDs + "permission_message", Text: "Allow Notes to access your contacts?"},
		{ID: controllerIDs + "permission_deny_button", Text: "Don't allow", Clickable: true, Bounds: [4]int{0, 0, 10, 10}},
	}}}
	if p := d.PromptIn(t.Context(), ui); p == nil || p.Choice("deny") == nil {
		t.Errorf("prompt %+v", p)
	}
	if _, err := d.FindPrompt(t.Context()); err == nil {
		t.Error("the phone was not asked which window has focus")
	}
}

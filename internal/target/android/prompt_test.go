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

func TestRolePromptInCapturedTrees(t *testing.T) {
	for _, c := range []struct {
		tree    string
		choices []string
	}{
		// "Set as default" is off until another app is picked.
		{"role", []string{"Firefox", "deny"}},
		{"role-picked", []string{"Chrome", "deny", "allow"}},
		// Android adds the box when an app it refused asks again.
		{"role-again", []string{"Firefox", "Don’t ask again", "deny"}},
		// With the box ticked, "Set as default" refuses for good.
		{"role-dont-ask", []string{"deny", "denyAlways"}},
	} {
		var root target.Node
		if err := json.Unmarshal(promptFile(t, c.tree+".json"), &root); err != nil {
			t.Fatal(err)
		}
		p := rolePromptInTree(&root)
		if p == nil {
			t.Errorf("%s: no prompt found", c.tree)
			continue
		}
		if p.Message != "Set Firefox as your default browser app?" || p.Permission != "defaultApp" || !reflect.DeepEqual(p.ChoiceNames(), c.choices) {
			t.Errorf("%s: got %q %q %q", c.tree, p.Message, p.Permission, p.ChoiceNames())
		}
		if promptInTree(&root) != nil {
			t.Errorf("%s: read as a runtime permission prompt", c.tree)
		}
		// A tap on the app's name lands on its row.
		if c.tree == "role" {
			if ch := p.ChoiceAt(323, 1405); ch == nil || ch.Name != "Firefox" {
				t.Errorf("the point on Firefox's name is %+v", ch)
			}
		}
	}
}

func TestAnAppCannotNameItselfAsAnAnswer(t *testing.T) {
	raw := strings.ReplaceAll(string(promptFile(t, "role.json")), `"text": "Firefox"`, `"text": "deny"`)
	var root target.Node
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		t.Fatal(err)
	}
	p := rolePromptInTree(&root)
	if p == nil || len(p.Choices) != 1 || p.Choices[0].Label != "Cancel" {
		t.Errorf("got %+v", p)
	}
}

func TestRolePromptNeedsItsActivity(t *testing.T) {
	dump := string(promptFile(t, "dumpsys-activities-role.txt"))
	if app, up := promptCaller(dump, roleActivity); !up || app != "org.mozilla.firefox" {
		t.Errorf("caller %q, up %v", app, up)
	}
	if _, up := promptCaller(dump, grantActivity); up {
		t.Error("the role prompt read as a runtime permission prompt")
	}
	if !promptFocused("Display: mDisplayId=0\n  mCurrentFocus=Window{d5f46af u0 com.google.android.permissioncontroller/com.android.permissioncontroller.role.ui.RequestRoleActivity}\n") {
		t.Error("the role prompt's window was not found")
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
	if got, up := promptCaller(string(promptFile(t, "dumpsys-activities.txt")), grantActivity); !up || got != "dev.bmcreations.promptdroid" {
		t.Errorf("caller %q, up %v", got, up)
	}
	raw, err := os.ReadFile("testdata/dumpsys-activities.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, up := promptCaller(string(raw), grantActivity); up || got != "" {
		t.Errorf("caller %q, up %v with no prompt up", got, up)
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

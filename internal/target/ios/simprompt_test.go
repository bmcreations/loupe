package ios

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"howett.net/plist"

	"github.com/bmcreations/loupe/internal/target"
)

// promptRoot writes a runtime root holding the few strings the captured
// prompts use, in the layout and binary format a real runtime has.
func promptRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "iOS [27.2]", "RuntimeRoot")
	write := func(framework, lang, table string, strs map[string]string) {
		dir := filepath.Join(root, "System/Library", framework, lang+".lproj")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := plist.Marshal(strs, plist.BinaryFormat)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, table), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const (
		tcc = "PrivateFrameworks/TCC.framework"
		uns = "PrivateFrameworks/UserNotificationsServer.framework"
		loc = "Frameworks/CoreLocation.framework"
	)
	write(tcc, "en", "Localizable.strings", map[string]string{
		"REQUEST_ACCESS_ALLOW": "Allow",
		"REQUEST_ACCESS_DENY":  "Don’t Allow",
		"REQUEST_ACCESS_LEARN_MORE_kTCCServiceAddressBook_LEARN_MORE": "Continue",
		"REQUEST_ACCESS_SERVICE_kTCCServiceAddressBook":               "Allow “%@” to access your contacts?",
		"REQUEST_ACCESS_SERVICE_kTCCServicePhotos":                    "Allow “%@” to access your photo library?",
		"REQUEST_ACCESS_ALLOW_kTCCServicePhotos":                      "Allow All Photos",
		"REQUEST_ACCESS_LIMITED_kTCCServicePhotos":                    "Select Photos",
		"REQUEST_ACCESS_SERVICE_kTCCServiceFaceID":                    "Allow “%@” to use Face\u00a0ID?",
		"REQUEST_ACCESS_SERVICE_kTCCServiceCottonwood":                "Allow “%@” to access Hand Structure & Movements? ",
		"REQUEST_ACCESS_SERVICE_kTCCServiceExposureNotification":      "Enable COVID-19 Exposure Logging and Notifications.",
	})
	write(tcc, "de", "Localizable.strings", map[string]string{
		"REQUEST_ACCESS_ALLOW": "Erlauben",
		"REQUEST_ACCESS_DENY":  "Nicht erlauben",
		"REQUEST_ACCESS_LEARN_MORE_kTCCServiceAddressBook_LEARN_MORE": "Fortfahren",
		"REQUEST_ACCESS_SERVICE_kTCCServiceAddressBook":               "Darf „%@“ auf deine Kontakte zugreifen?",
	})
	write(uns, "de", "Localizable.strings", map[string]string{
		"USER_NOTIFICATION_PERMISSION_ALERT_TITLE": "„%@“ möchte dir Mitteilungen senden",
		"PERMISSION_ALERT_ALLOW":                   "Erlauben",
		"PERMISSION_ALERT_DENY":                    "Nicht erlauben",
	})
	write(loc, "en", "locationd.strings", map[string]string{
		"LOCATION_CLIENT_PERMISSION_WHENINUSE":        "Allow “%@” to use your location?",
		"LOCATION_CLIENT_PERMISSION_ONETIME_BUTTON":   "Allow Once",
		"LOCATION_CLIENT_PERMISSION_WHENINUSE_BUTTON": "Allow While Using App",
		"LOCATION_CLIENT_PERMISSION_NEVER_BUTTON":     "Don’t Allow",
		"PRECISE_ON_PILL_BUTTON_TITLE":                "Precise: On",
	})
	write(loc, "de", "locationd.strings", map[string]string{
		"LOCATION_CLIENT_PERMISSION_WHENINUSE":        "Darf „%@“ deinen Standort verwenden?",
		"LOCATION_CLIENT_PERMISSION_ONETIME_BUTTON":   "Einmal erlauben",
		"LOCATION_CLIENT_PERMISSION_WHENINUSE_BUTTON": "Beim Verwenden der App erlauben",
		"LOCATION_CLIENT_PERMISSION_NEVER_BUTTON":     "Nicht erlauben",
	})
	return root
}

func readPromptTree(t *testing.T, name string) *target.UI {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata/prompts", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var root target.Node
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	return &target.UI{Root: &root}
}

func screen(root, title string, buttons ...string) *target.UI {
	r := &target.Node{Class: "Application", Text: root, Children: []*target.Node{{Class: "StaticText", Text: title}}}
	for _, b := range buttons {
		r.Children = append(r.Children, &target.Node{Class: "Button", Text: b, Clickable: true})
	}
	return &target.UI{Root: r}
}

func promptOf(cat *promptCatalogue, ui *target.UI) *target.Prompt {
	if !promptShaped(ui) {
		return nil
	}
	return cat.prompt(ui)
}

func TestPromptsFromCapturedTrees(t *testing.T) {
	cat, err := loadPromptCatalogue(promptRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tree, permission, message string
		choices                   []string
	}{
		{"sim-de-contacts", "contacts", "Darf „PromptSim“ auf deine Kontakte zugreifen?", []string{"deny", "continue"}},
		{"sim-de-location", "location", "Darf „PromptSim“ deinen Standort verwenden?", []string{"allowOnce", "allowWhileUsing", "deny"}},
		{"sim-de-notify", "notifications", "„PromptSim“ möchte dir Mitteilungen senden", []string{"deny", "allow"}},
		// The map's "Precise: On" switch is a button too, and not an answer.
		{"phone-en-location", "location", "Allow “PromptSim” to use your location?", []string{"allowOnce", "allowWhileUsing", "deny"}},
	} {
		p := promptOf(cat, readPromptTree(t, c.tree))
		if p == nil {
			t.Errorf("%s: no prompt found", c.tree)
			continue
		}
		if p.App != "PromptSim" || p.Permission != c.permission || p.Message != c.message {
			t.Errorf("%s: got app %q permission %q message %q", c.tree, p.App, p.Permission, p.Message)
		}
		if got := p.ChoiceNames(); !reflect.DeepEqual(got, c.choices) {
			t.Errorf("%s: choices %q, want %q", c.tree, got, c.choices)
		}
	}
	p := promptOf(cat, readPromptTree(t, "sim-de-contacts"))
	if d := p.ChoiceAt(381, 1628); d == nil || d.Name != "deny" {
		t.Errorf("the deny button's centre finds %+v", d)
	}
	if d := p.ChoiceAt(603, 1354); d != nil {
		t.Errorf("the title finds %+v", d)
	}
}

func TestPromptNeedsBothChecks(t *testing.T) {
	cat, err := loadPromptCatalogue(promptRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	const title = "Allow “Notes” to access your contacts?"
	for name, ui := range map[string]*target.UI{
		"an alert the app drew":            readPromptTree(t, "sim-de-own"),
		"the system's title under an app":  screen("Notes", title, "Don’t Allow", "Continue"),
		"a home screen":                    screen(" ", "Notes", "Search"),
		"a title with nothing to press":    screen(" ", title),
		"a title loupe leaves out, no app": screen(" ", "Enable COVID-19 Exposure Logging and Notifications.", "Allow"),
		"a title with an empty name":       screen(" ", "Allow “” to access your contacts?", "Allow"),
		"no tree":                          nil,
	} {
		if p := promptOf(cat, ui); p != nil {
			t.Errorf("%s: read as %+v", name, p)
		}
	}
	if promptOf(cat, screen(" ", title, "Don’t Allow", "Continue")) == nil {
		t.Error("the prompt itself was not found")
	}
}

func TestPromptText(t *testing.T) {
	cat, err := loadPromptCatalogue(promptRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		title      string
		buttons    []string
		app        string
		permission string
		choices    []string
	}{
		{"Allow “Notes” to access your photo library?", []string{"Select Photos…", "Allow All Photos", "Select Photos", "Don’t Allow"},
			"Notes", "photos", []string{"Select Photos…", "allow", "allowLimited", "deny"}},
		// The strings file has a no-break space here and a trailing space below.
		{"Allow “Notes” to use Face ID?", []string{"Don’t Allow", "Allow"}, "Notes", "faceID", []string{"deny", "allow"}},
		{"Allow “Notes” to access Hand Structure & Movements?", []string{"Allow"}, "Notes", "cottonwood", []string{"allow"}},
		{"Allow “\u2068Notes\u2069” to access your contacts?", []string{"Continue"}, "Notes", "contacts", []string{"continue"}},
	} {
		p := promptOf(cat, screen(" ", c.title, c.buttons...))
		if p == nil {
			t.Errorf("%q: no prompt", c.title)
			continue
		}
		if p.App != c.app || p.Permission != c.permission || !reflect.DeepEqual(p.ChoiceNames(), c.choices) {
			t.Errorf("%q: got %q %q %q", c.title, p.App, p.Permission, p.ChoiceNames())
		}
	}
}

func TestPromptCatalogueNeedsStrings(t *testing.T) {
	if _, err := loadPromptCatalogue(t.TempDir()); err == nil {
		t.Error("an empty root loaded")
	}
}

// TestPromptCatalogueOfInstalledRuntimes reads the runtimes on this Mac, when
// there are any, so a runtime that moves its strings shows up here.
func TestPromptCatalogueOfInstalledRuntimes(t *testing.T) {
	if testing.Short() {
		t.Skip("runs simctl")
	}
	runtimes, err := ListSimRuntimes(t.Context())
	if err != nil {
		t.Skip(err)
	}
	for _, r := range runtimes {
		cat, err := loadPromptCatalogue(r.Root)
		if err != nil {
			t.Errorf("%s: %v", r.ID, err)
			continue
		}
		// Apple rewords titles between versions: this German one is iOS 27's,
		// and iOS 26 shows it as „%@“ möchte auf „Kontakte“ zugreifen.
		tree := readPromptTree(t, "sim-de-contacts")
		if strings.Contains(r.ID, ".iOS-26-") {
			tree = screen(" ", "„PromptSim“ möchte auf „Kontakte“ zugreifen.", "Nicht erlauben", "Fortfahren")
		}
		p := promptOf(cat, tree)
		if p == nil || p.Permission != "contacts" || !reflect.DeepEqual(p.ChoiceNames(), []string{"deny", "continue"}) {
			t.Errorf("%s: German contacts read as %+v", r.ID, p)
		}
		p = promptOf(cat, readPromptTree(t, "phone-en-location"))
		if p == nil || p.Permission != "location" || !reflect.DeepEqual(p.ChoiceNames(), []string{"allowOnce", "allowWhileUsing", "deny"}) {
			t.Errorf("%s: English location read as %+v", r.ID, p)
		}
		t.Logf("%s: %d titles", r.ID, len(cat.titles))
	}
}

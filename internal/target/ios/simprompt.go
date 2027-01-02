package ios

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"howett.net/plist"

	"github.com/bmcreations/loupe/internal/target"
)

var _ target.Prompter = (*Simulator)(nil)

// FindPrompt skips the tree only when AX confirms an ordinary app in front.
// System screens can be prompts even when they only answer hit tests.
func (s *Simulator) FindPrompt(ctx context.Context) (*target.Prompt, error) {
	if err := s.requireBooted(); err != nil {
		return nil, err
	}
	if s.input().ordinaryApp(ctx) {
		return nil, nil
	}
	w, h, err := s.ScreenSize(ctx)
	if err != nil {
		return nil, err
	}
	ui, err := s.dumpTree(ctx, w, h)
	if err != nil {
		return nil, err
	}
	bare := bareScreen(ui)
	if bare {
		s.fillScreen(ctx, ui)
	}
	p := s.PromptIn(ctx, ui)
	// Elements found by hit tests do not mean the app is back: while a prompt
	// animates out they can already be the app's.
	if p == nil && bare {
		return nil, target.ErrScreenBetween
	}
	return p, nil
}

// PromptIn implements target.Prompter. The strings are read only for a screen
// that has a prompt's shape, so an ordinary tree read costs nothing here.
func (s *Simulator) PromptIn(ctx context.Context, ui *target.UI) (p *target.Prompt) {
	// Inspect can find a prompt before any input does. Keep checking the tree
	// through dismissal, when AX can already name the app underneath.
	if ui != nil && ui.Root != nil {
		defer func() {
			s.input().promptPending.Store(p != nil || ui.Probed || bareScreen(ui))
		}()
	}
	if !promptShaped(ui) {
		return nil
	}
	s.mu.Lock()
	runtime := s.info.Runtime
	s.mu.Unlock()
	cat, err := promptCatalogueFor(ctx, runtime)
	if err != nil {
		return nil
	}
	return cat.prompt(ui)
}

// promptShaped is the first of two checks. A system prompt's root is named by
// a single space, where an alert the app drew has the app's name; the Home
// Screen's root is a space too, so the title must also match (prompt).
func promptShaped(ui *target.UI) bool {
	if ui == nil || ui.Root == nil || ui.Root.Text != " " {
		return false
	}
	texts, buttons := promptParts(ui.Root)
	return len(texts) > 0 && len(buttons) > 0
}

func promptParts(root *target.Node) (texts, buttons []*target.Node) {
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		switch n.Class {
		case "StaticText":
			texts = append(texts, n)
		case "Button":
			buttons = append(buttons, n)
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	return texts, buttons
}

// promptTitle is one title the system can ask with, in one language.
type promptTitle struct {
	target.PromptText
	permission string
	whole      string            // set for a title that names no app, in place of PromptText
	buttons    map[string]string // label to choice name, in that language
	counted    []countedButton
}

// countedButton is a button whose label holds a number, "Share All 6 Contacts".
type countedButton struct {
	target.PromptText
	name string
}

func (t promptTitle) match(shown string) (app string, ok bool) {
	if t.whole != "" {
		return "", strings.TrimSpace(shown) == t.whole
	}
	return t.Match(shown)
}

func (t promptTitle) literal() int {
	if t.whole != "" {
		return len([]rune(t.whole))
	}
	return t.Literal()
}

// choice names the button with this label, or returns "".
func (t promptTitle) choice(label string) string {
	label = strings.TrimSpace(label)
	if name := t.buttons[label]; name != "" {
		return name
	}
	for _, c := range t.counted {
		if n, ok := c.Match(label); ok && isCount(n) {
			return c.name
		}
	}
	return ""
}

// isCount accepts any script's digits, with separators between them.
func isCount(s string) bool {
	digits := 0
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			digits++
		case unicode.IsLetter(r):
			return false
		}
	}
	return digits > 0
}

// promptCatalogue is every permission title of one runtime, in every language
// it ships. Matching against all of them means loupe never has to know which
// language the simulator is set to.
type promptCatalogue struct {
	titles []promptTitle
}

// prompt is the second check: a text on screen that is one of the system's
// permission titles. The title with the most text of its own wins, since a
// short one in another language can match around a long "app name".
//
// Every prompt but the contacts one's second screen is in the tree, so on a
// probed screen only that one counts: the rest can be an app's own alert, seen
// under the system's root while a prompt animates out.
func (c *promptCatalogue) prompt(ui *target.UI) *target.Prompt {
	texts, buttons := promptParts(ui.Root)
	var (
		best  []promptTitle
		title *target.Node
		app   string
	)
	for _, t := range texts {
		for _, pt := range c.titles {
			if ui.Probed && pt.whole == "" {
				continue
			}
			name, ok := pt.match(t.Text)
			if !ok {
				continue
			}
			switch {
			case len(best) == 0 || pt.literal() > best[0].literal():
				best, title, app = []promptTitle{pt}, t, name
			case pt.literal() == best[0].literal() && t == title:
				best = append(best, pt)
			}
		}
	}
	if len(best) == 0 {
		return nil
	}
	p := &target.Prompt{App: app, Permission: best[0].permission, Message: strings.TrimSpace(title.Text)}
	for _, b := range buttons {
		name := ""
		for _, pt := range best {
			if name = pt.choice(b.Text); name != "" {
				break
			}
		}
		// The location prompt's "Precise: On" switch changes the question
		// rather than answering it.
		if name != promptNotAChoice {
			p.AddChoice(name, b)
		}
	}
	// A title that names no app is only the system's with its two answers and no
	// other button. While the screen slides in, hit tests also find the app's.
	if len(p.Choices) == 0 || best[0].whole != "" &&
		(len(buttons) != 2 || p.Choice("allow") == nil || p.Choice("allowLimited") == nil) {
		return nil
	}
	return p
}

const promptNotAChoice = "-"

// promptButtonKeys names each button string, by key. Where one language uses
// the same label for two of them, the first listed wins.
var promptButtonKeys = []struct{ key, name string }{
	{"PRECISE_ON_PILL_BUTTON_TITLE", promptNotAChoice},
	{"PRECISE_OFF_PILL_BUTTON_TITLE", promptNotAChoice},
	{"REQUEST_ACCESS_ALLOW", "allow"},
	{"REQUEST_ACCESS_DENY", "deny"},
	{"PERMISSION_ALERT_ALLOW", "allow"},
	{"PERMISSION_ALERT_DENY", "deny"},
	{"PERMISSION_ALERT_DELIVERY_SCHEDULED", "allowInSummary"},
	{"LOCATION_CLIENT_PERMISSION_OK", "allow"},
	{"LOCATION_CLIENT_PERMISSION_NEVER_BUTTON", "deny"},
	{"LOCATION_CLIENT_PERMISSION_ONETIME_BUTTON", "allowOnce"},
	{"LOCATION_CLIENT_PERMISSION_TEMPORARY_PRECISE_YES_BUTTON", "allowOnce"},
	{"LOCATION_CLIENT_PERMISSION_TEMPORARY_PRECISE_NO_BUTTON", "deny"},
	{"LOCATION_CLIENT_PERMISSION_WHENINUSE_BUTTON", "allowWhileUsing"},
	{"LOCATION_CLIENT_PERMISSION_KEEP_WHENINUSE_BUTTON", "keepWhileUsing"},
	{"LOCATION_CLIENT_PERMISSION_WHENINUSE_ONLY_BUTTON", "allowWhileUsing"},
	{"LOCATION_CLIENT_PERMISSION_ALWAYS_BUTTON", "allowAlways"},
	{"LOCATION_CLIENT_PERMISSION_KEEP_ALWAYS_BUTTON", "allowAlways"},
	{"LOCATION_CLIENT_PERMISSION_INCIDENTAL_USE_MODE_YES_BUTTON", "allow"},
	{"LOCATION_CLIENT_PERMISSION_INCIDENTAL_USE_MODE_NO_BUTTON", "deny"},
	{"LOCATION_CLIENT_PERMISSION_ALLOW_LOCATION_BUTTONS", "allow"},
	{"LOCATION_CLIENT_PERMISSION_DENY_LOCATION_BUTTONS", "deny"},
	// Contacts asks in two steps: Continue leads to a second screen, which
	// only answers hit tests (bareScreen) and has no button to refuse with.
	{"REQUEST_ACCESS_LEARN_MORE_kTCCServiceAddressBook_LEARN_MORE", "continue"},
}

// The contacts prompt's second screen. Its title names no app, so it counts
// only with its own buttons, never with another prompt's.
const (
	contactsAccessTitle   = "GET_STARTED_TITLE"
	contactsAccessLimited = "GET_STARTED_SELECT_CONTACTS_BUTTON"
	contactsAccessAll     = "GET_STARTED_ALLOW_FULL_ACCESS_BUTTON"
	contactsAccessAllN    = "GET_STARTED_ALLOW_FULL_ACCESS_WITH_COUNT_BUTTON %lld"
)

// promptButtonPrefixes covers the buttons a service has of its own, tried
// after promptButtonKeys.
var promptButtonPrefixes = []struct{ prefix, name string }{
	{"REQUEST_ACCESS_ALLOW_kTCCService", "allow"},
	{"REQUEST_ACCESS_DENY_kTCCService", "deny"},
	{"REQUEST_ACCESS_DONT_ALLOW_kTCCService", "deny"},
	{"REQUEST_ACCESS_ADD_kTCCService", "allow"},
	{"REQUEST_ACCESS_FULL_kTCCService", "allow"},
	{"REQUEST_ACCESS_LIMITED_kTCCService", "allowLimited"},
}

// tccPermission names the services an app under test is likely to ask for.
// The rest keep Apple's name with a lower-case first letter.
var tccPermission = map[string]string{
	"AddressBook":         "contacts",
	"ContactsFull":        "contacts",
	"ContactsLimited":     "contacts",
	"BluetoothAlways":     "bluetooth",
	"BluetoothPeripheral": "bluetooth",
	"BluetoothWhileInUse": "bluetooth",
	"Calendar":            "calendar",
	"Camera":              "camera",
	"FaceID":              "faceID",
	"FocusStatus":         "focusStatus",
	"MediaLibrary":        "mediaLibrary",
	"Microphone":          "microphone",
	"Motion":              "motion",
	"NearbyInteraction":   "nearbyInteraction",
	"Photos":              "photos",
	"PhotosAdd":           "photosAdd",
	"Reminders":           "reminders",
	"Siri":                "siri",
	"SpeechRecognition":   "speechRecognition",
	"UserTracking":        "tracking",
	"Willow":              "home",
}

// promptPermission names the permission a title key asks for, or "" when the
// key is not a title.
func promptPermission(key string) string {
	switch key {
	case "USER_NOTIFICATION_PERMISSION_ALERT_TITLE":
		return "notifications"
	case "CRITICAL_ALERT_PERMISSION_ALERT_TITLE":
		return "criticalAlerts"
	case "LOCATION_CLIENT_PERMISSION",
		"LOCATION_CLIENT_PERMISSION_WHENINUSE",
		"LOCATION_CLIENT_PERMISSION_ALWAYS",
		"LOCATION_CLIENT_PERMISSION_UPGRADE_WHENINUSE_ALWAYS",
		"LOCATION_CLIENT_PERMISSION_PLAIN_WHEN_IN_USE_TITLE",
		"LOCATION_CLIENT_PERMISSION_TEMPORARY_PRECISE_TITLE",
		"LOCATION_CLIENT_PERMISSION_INCIDENTAL_USE_MODE_TITLE",
		"LOCATION_CLIENT_PERMISSION_TITLE_FOR_LOCATION_BUTTONS",
		"LOCATION_CLIENT_PERMISSION_PLAIN_TITLE_FOR_LOCATION_BUTTONS",
		"LOCATION_CLIENT_PERMISSION_TITLE_FOR_LEARNED_ROUTES_BUTTONS",
		"LOCATION_CLIENT_PERMISSION_TITLE_FOR_VISIT_HISTORY_BUTTONS":
		return "location"
	}
	kind, service, ok := strings.Cut(key, "_kTCCService")
	if !ok || service == "" {
		return ""
	}
	if !strings.HasPrefix(kind, "REQUEST_ACCESS_SERVICE") &&
		kind != "REQUEST_ACCESS_SETTINGS_FULL" && kind != "REQUEST_ACCESS_UPGRADE" {
		return ""
	}
	service, _, _ = strings.Cut(service, "_")
	if name := tccPermission[service]; name != "" {
		return name
	}
	return strings.ToLower(service[:1]) + service[1:]
}

// promptTables are the strings files the prompts are drawn from, under a
// runtime's root. The last is the contacts prompt's second screen, which is an
// app of its own.
var promptTables = []struct{ dir, table string }{
	{"System/Library/PrivateFrameworks/TCC.framework", "Localizable.strings"},
	{"System/Library/PrivateFrameworks/UserNotificationsServer.framework", "Localizable.strings"},
	{"System/Library/Frameworks/CoreLocation.framework", "locationd.strings"},
	{"Applications/LimitedAccessPromptView.app", "Localizable.strings"},
}

// loadPromptCatalogue reads every language's prompt strings under a runtime
// root.
func loadPromptCatalogue(root string) (*promptCatalogue, error) {
	langs := map[string]map[string]string{} // en.lproj to key to text
	for _, t := range promptTables {
		files, err := filepath.Glob(filepath.Join(globQuote(root), t.dir, "*.lproj", t.table))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			raw, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			var table map[string]any
			if _, err := plist.Unmarshal(raw, &table); err != nil {
				return nil, fmt.Errorf("parse %s: %w", f, err)
			}
			lang := filepath.Base(filepath.Dir(f))
			if langs[lang] == nil {
				langs[lang] = map[string]string{}
			}
			for k, v := range table {
				if s, ok := v.(string); ok {
					langs[lang][k] = s
				}
			}
		}
	}
	names := make([]string, 0, len(langs))
	for l := range langs {
		names = append(names, l)
	}
	sort.Strings(names)
	cat := &promptCatalogue{}
	for _, l := range names {
		cat.add(langs[l])
	}
	if len(cat.titles) == 0 {
		return nil, fmt.Errorf("no permission prompt strings under %s", root)
	}
	return cat, nil
}

// globQuote escapes a path for use inside a Glob pattern.
func globQuote(p string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(p)
}

// add takes one language's strings.
func (c *promptCatalogue) add(table map[string]string) {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	buttons := map[string]string{}
	name := func(key, choice string) {
		label := strings.TrimSpace(table[key])
		if label != "" && buttons[label] == "" {
			buttons[label] = choice
		}
	}
	for _, b := range promptButtonKeys {
		name(b.key, b.name)
	}
	for _, b := range promptButtonPrefixes {
		for _, k := range keys {
			if strings.HasPrefix(k, b.prefix) {
				name(k, b.name)
			}
		}
	}

	if whole := strings.TrimSpace(table[contactsAccessTitle]); whole != "" {
		t := promptTitle{whole: whole, permission: "contacts", buttons: map[string]string{}}
		for _, b := range []struct{ key, name string }{{contactsAccessLimited, "allowLimited"}, {contactsAccessAll, "allow"}} {
			if label := strings.TrimSpace(table[b.key]); label != "" {
				t.buttons[label] = b.name
			}
		}
		label := strings.NewReplacer("%lld", "%@", "%1$lld", "%@").Replace(table[contactsAccessAllN])
		if text, ok := target.ParsePromptText(label); ok {
			t.counted = []countedButton{{text, "allow"}}
		}
		c.titles = append(c.titles, t)
	}

	// Several services share one title. The plain service sorts before its
	// variants, and a named one is preferred over Apple's own names.
	for _, named := range []bool{true, false} {
		for _, k := range keys {
			perm := promptPermission(k)
			if perm == "" || namedPermission(perm) != named {
				continue
			}
			if text, ok := target.ParsePromptText(table[k]); ok {
				c.titles = append(c.titles, promptTitle{PromptText: text, permission: perm, buttons: buttons})
			}
		}
	}
}

func namedPermission(perm string) bool {
	switch perm {
	case "notifications", "criticalAlerts", "location":
		return true
	}
	for _, n := range tccPermission {
		if n == perm {
			return true
		}
	}
	return false
}

// promptCatalogues holds each runtime's catalogue once read. A failure is kept
// for promptRetryAfter, so a runtime without the strings does not run simctl
// on every input.
var promptCatalogues struct {
	sync.Mutex
	byRuntime map[string]promptLoad
}

type promptLoad struct {
	cat *promptCatalogue
	err error
	at  time.Time
}

const promptRetryAfter = time.Minute

func promptCatalogueFor(ctx context.Context, runtime string) (*promptCatalogue, error) {
	c := &promptCatalogues
	c.Lock()
	defer c.Unlock()
	if l, ok := c.byRuntime[runtime]; ok && (l.err == nil || time.Since(l.at) < promptRetryAfter) {
		return l.cat, l.err
	}
	cat, err := readPromptCatalogue(ctx, runtime)
	if ctx.Err() != nil && err != nil {
		return nil, err // the caller ran out of time, which says nothing about the runtime
	}
	if err != nil {
		log.Printf("permission prompts on %s will not be recognised: %v", runtime, err)
	}
	if c.byRuntime == nil {
		c.byRuntime = map[string]promptLoad{}
	}
	c.byRuntime[runtime] = promptLoad{cat: cat, err: err, at: time.Now()}
	return cat, err
}

func readPromptCatalogue(ctx context.Context, runtime string) (*promptCatalogue, error) {
	runtimes, err := ListSimRuntimes(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range runtimes {
		if r.ID == runtime && r.Root != "" {
			return loadPromptCatalogue(r.Root)
		}
	}
	return nil, fmt.Errorf("simctl lists no runtime root for %q", runtime)
}

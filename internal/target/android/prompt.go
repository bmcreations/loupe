package android

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

var (
	_ target.Prompter = (*Device)(nil)
	_ target.Prompter = (*Emulator)(nil)
)

// grantActivity is the system activity that asks for a runtime permission.
const grantActivity = "GrantPermissionsActivity"

// FindPrompt asks the running emulator behind this AVD.
func (e *Emulator) FindPrompt(ctx context.Context) (*target.Prompt, error) {
	in := e.current()
	if in == nil {
		return nil, fmt.Errorf("%s is not running", e.cfg.AVD)
	}
	return in.FindPrompt(ctx)
}

// PromptIn asks the running emulator behind this AVD.
func (e *Emulator) PromptIn(ctx context.Context, ui *target.UI) *target.Prompt {
	if in := e.current(); in != nil {
		return in.PromptIn(ctx, ui)
	}
	return nil
}

// FindPrompt asks which window has focus, about 20ms, and reads the tree only
// when it is the permission prompt's. Emulators only: a prompt on a physical
// phone is its owner's to answer, and loupe does not report one yet.
func (t *Device) FindPrompt(ctx context.Context) (*target.Prompt, error) {
	if t.kind != target.KindEmulator {
		return nil, nil
	}
	out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "window", "displays")
	if err != nil {
		return nil, fmt.Errorf("read focused window: %w", err)
	}
	if !promptFocused(out) {
		return nil, nil
	}
	ui, err := t.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	return t.PromptIn(ctx, ui), nil
}

// promptFocused reports whether display 0's focused window is the permission
// prompt, from a dumpsys window displays dump.
func promptFocused(dump string) bool {
	rest, ok := afterDisplayZero(dump)
	if !ok {
		return false
	}
	_, focus, ok := strings.Cut(rest, "mCurrentFocus=")
	if !ok {
		return false
	}
	focus, _, _ = strings.Cut(focus, "\n")
	return strings.Contains(focus, "."+grantActivity+"}")
}

// PromptIn implements target.Prompter. The prompt is known by its message's
// resource ID; the asking app and the permission are not in the tree, so a
// prompt costs one or two more device calls.
func (t *Device) PromptIn(ctx context.Context, ui *target.UI) *target.Prompt {
	if t.kind != target.KindEmulator || ui == nil {
		return nil
	}
	p := promptInTree(ui.Root)
	if p == nil {
		return nil
	}
	if out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "activity", "activities"); err == nil {
		p.App = promptCaller(out)
	}
	p.Permission = t.prompts.permission(p.Message, func() (string, error) {
		return t.adb.Shell(ctx, t.info.Serial, promptStringsScript())
	})
	return p
}

// controllerIDs is the resource package of the permission controller, which
// is this on Google's builds too, where the installed package is
// com.google.android.permissioncontroller.
const controllerIDs = "com.android.permissioncontroller:id/"

// promptChoiceIDs names the buttons. The "no upgrade" ones answer a request
// for more than the app already has, by leaving things as they are.
var promptChoiceIDs = map[string]string{
	"permission_allow_button":                                  "allow",
	"permission_allow_all_button":                              "allow",
	"permission_allow_always_button":                           "allowAlways",
	"permission_allow_foreground_only_button":                  "allowWhileUsing",
	"permission_allow_one_time_button":                         "allowOnce",
	"permission_allow_selected_button":                         "allowLimited",
	"permission_deny_button":                                   "deny",
	"permission_deny_and_dont_ask_again_button":                "deny",
	"permission_dont_allow_more_selected_button":               "deny",
	"permission_no_upgrade_button":                             "keep",
	"permission_no_upgrade_and_dont_ask_again_button":          "keep",
	"permission_no_upgrade_one_time_button":                    "keep",
	"permission_no_upgrade_one_time_and_dont_ask_again_button": "keep",
}

func promptInTree(root *target.Node) *target.Prompt {
	var (
		message string
		buttons []*target.Node
	)
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		if n == nil {
			return
		}
		if id, ok := strings.CutPrefix(n.ID, controllerIDs); ok {
			switch {
			case id == "permission_message":
				message = strings.TrimSpace(n.Text)
			case strings.HasPrefix(id, "permission_") && strings.HasSuffix(id, "_button") && n.Clickable:
				buttons = append(buttons, n)
			}
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	if message == "" || len(buttons) == 0 {
		return nil
	}
	p := &target.Prompt{Message: message, Permission: target.PromptUnknown}
	for _, b := range buttons {
		p.AddChoice(promptChoiceIDs[strings.TrimPrefix(b.ID, controllerIDs)], b)
	}
	return p
}

// promptCaller reads the package that started the prompt from dumpsys
// activity activities: launchedFromPackage in the prompt's own Hist record.
func promptCaller(dump string) string {
	in := false
	for _, line := range strings.Split(dump, "\n") {
		if strings.Contains(line, "* Hist ") {
			in = strings.Contains(line, "."+grantActivity+" ")
			continue
		}
		if !in {
			continue
		}
		if _, v, ok := strings.Cut(line, "launchedFromPackage="); ok {
			if f := strings.Fields(v); len(f) > 0 && f[0] != "null" {
				return f[0]
			}
			return ""
		}
	}
	return ""
}

// promptGroups maps the permission controller's group names, as they end its
// question strings, to loupe's permission names.
var promptGroups = []struct{ group, permission string }{
	{"contacts", "contacts"},
	{"calendar", "calendar"},
	{"camera", "camera"},
	{"microphone", "microphone"},
	{"location", "location"},
	{"coarselocation", "location"},
	{"notifications", "notifications"},
	{"phone", "phone"},
	{"sms", "sms"},
	{"calllog", "callLog"},
	{"storage", "storage"},
	{"storage_isolated", "storage"},
	{"read_media_visual", "photos"},
	{"read_media_aural", "mediaLibrary"},
	{"activityRecognition", "motion"},
	{"sensors", "sensors"},
	{"nearby_devices", "nearbyDevices"},
}

// promptStringKinds are the questions a group has: the first request, one for
// use in the background, and one for more than was granted before.
var promptStringKinds = []string{"permgrouprequest", "permgroupbackgroundrequest", "permgroupupgraderequest"}

// promptStringsScript prints "<string name>=<text>" for each question, in the
// device's language, from the permission controller's own resources. Every
// word in it is a constant.
func promptStringsScript() string {
	var names []string
	for _, k := range promptStringKinds {
		for _, g := range promptGroups {
			names = append(names, k+"_"+g.group)
		}
	}
	return "p=com.google.android.permissioncontroller; pm path $p >/dev/null 2>&1 || p=com.android.permissioncontroller; " +
		"for s in " + strings.Join(names, " ") + "; do " +
		"echo \"$s=$(cmd overlay lookup $p com.android.permissioncontroller:string/$s 2>/dev/null)\"; done"
}

type promptQuestion struct {
	target.PromptText
	permission string
}

func parsePromptStrings(out string) []promptQuestion {
	perms := map[string]string{}
	for _, g := range promptGroups {
		perms[g.group] = g.permission
	}
	var qs []promptQuestion
	for _, line := range strings.Split(out, "\n") {
		name, text, _ := strings.Cut(strings.TrimRight(line, "\r"), "=")
		_, group, _ := strings.Cut(name, "_")
		if perms[group] == "" {
			continue
		}
		if t, ok := target.ParsePromptText(text); ok {
			qs = append(qs, promptQuestion{t, perms[group]})
		}
	}
	return qs
}

// promptStrings caches the questions. They change with the device's language,
// so a message none of them matches reads them again, but not more often than
// promptStringsEvery: a prompt loupe has no name for would otherwise pay for
// the read on every input.
type promptStrings struct {
	mu        sync.Mutex
	questions []promptQuestion
	readAt    time.Time
}

const promptStringsEvery = 30 * time.Second

func (s *promptStrings) permission(message string, read func() (string, error)) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if perm := matchQuestion(s.questions, message); perm != "" {
		return perm
	}
	if !s.readAt.IsZero() && time.Since(s.readAt) < promptStringsEvery {
		return target.PromptUnknown
	}
	out, err := read()
	if err != nil {
		return target.PromptUnknown
	}
	s.questions, s.readAt = parsePromptStrings(out), time.Now()
	if perm := matchQuestion(s.questions, message); perm != "" {
		return perm
	}
	return target.PromptUnknown
}

func matchQuestion(qs []promptQuestion, message string) string {
	best, perm := 0, ""
	for _, q := range qs {
		if _, ok := q.Match(message); ok && q.Literal() > best {
			best, perm = q.Literal(), q.permission
		}
	}
	return perm
}

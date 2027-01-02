package android

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

var (
	_ target.Prompter = (*Device)(nil)
	_ target.Prompter = (*Emulator)(nil)
)

const (
	// grantActivity is the system activity that asks for a runtime permission.
	grantActivity = "GrantPermissionsActivity"
	// roleActivity asks to make an app the default browser, SMS app and so on.
	roleActivity = "RequestRoleActivity"
)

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

// FindPrompt checks the focused window on every call and reads the tree
// only when a prompt has focus.
func (t *Device) FindPrompt(ctx context.Context) (*target.Prompt, error) {
	slot := inputDisplaySlot(ctx)
	if slot != nil {
		slot.Store(nil)
	}
	out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "window", "displays")
	if err != nil {
		return nil, fmt.Errorf("read focused window: %w", err)
	}
	// Age the geometry from receipt of the dump. The shell round trip can
	// take longer than the one frame allowed for dispatch.
	read := time.Now()
	if !promptFocused(out) {
		if slot != nil {
			if panel, ok := inputPanel(out); ok {
				slot.Store(&inputDisplay{device: t, panel: panel, read: read})
			}
		}
		return nil, nil
	}
	ui, err := t.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	if p := t.PromptIn(ctx, ui); p != nil {
		return p, nil
	}
	// The prompt just closed, or its buttons are not ones loupe knows.
	return nil, target.ErrScreenBetween
}

// promptFocused reports whether display 0's focused window is a prompt, from a
// dumpsys window displays dump.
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
	return strings.Contains(focus, "."+grantActivity+"}") || strings.Contains(focus, "."+roleActivity+"}")
}

// PromptIn implements target.Prompter. The prompt is known by its message's
// resource ID; the asking app and the permission are not in the tree, so a
// prompt costs one or two more device calls.
func (t *Device) PromptIn(ctx context.Context, ui *target.UI) *target.Prompt {
	if ui == nil {
		return nil
	}
	p := promptInTree(ui.Root)
	if p == nil {
		return t.rolePromptIn(ctx, ui)
	}
	if out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "activity", "activities"); err == nil {
		p.App, _ = promptCaller(out, grantActivity)
	}
	p.Permission = t.prompts.permission(p.Message, func() (string, error) {
		return t.adb.Shell(ctx, t.info.Serial, promptStringsScript())
	})
	return p
}

// rolePromptIn is PromptIn for a request to become a default app. Its tree has
// less of its own to go by than a permission's, so the activity has to be there
// too. A failed look leaves the tree's word for it.
func (t *Device) rolePromptIn(ctx context.Context, ui *target.UI) *target.Prompt {
	p := rolePromptInTree(ui.Root)
	if p == nil {
		return nil
	}
	if out, err := t.adb.Shell(ctx, t.info.Serial, "dumpsys", "activity", "activities"); err == nil {
		app, up := promptCaller(out, roleActivity)
		if !up {
			return nil
		}
		p.App = app
	}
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

// roleAnswers are the choices a role prompt's own buttons take. An app with one
// of these for a name is left out, so that an answer never picks it instead.
var roleAnswers = []string{"allow", "deny", "denyAlways"}

// rolePromptInTree reads a request to become a default app: a list of the apps
// that could be, a box that stops the app asking again, which Android adds from
// the second request on, and two buttons. The positive one is off until an app
// other than the current default is picked, so the apps are choices too, by
// name. With the box ticked it refuses for good, whatever its label says.
func rolePromptInTree(root *target.Node) *target.Prompt {
	p := &target.Prompt{Permission: "defaultApp"}
	never := false
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		if n == nil {
			return
		}
		switch n.ID {
		case controllerIDs + "title":
			if p.Message == "" {
				p.Message = strings.TrimSpace(n.Text)
			}
		case controllerIDs + "list":
			for _, row := range n.Children {
				if name, ok := roleAppOffered(row); ok && !slices.Contains(roleAnswers, name) {
					app := row.Leaf()
					app.Text = name
					p.AddChoice(name, app)
				}
			}
			return
		case controllerIDs + "dont_ask_again":
			if never = n.Checked; !never {
				p.AddChoice("", n)
			}
		case "android:id/button2":
			p.AddChoice("deny", n)
		case "android:id/button1":
			switch {
			case n.Disabled:
			case never:
				p.AddChoice("denyAlways", n)
			default:
				p.AddChoice("allow", n)
			}
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	if p.Message == "" || p.Choice("deny") == nil {
		return nil
	}
	return p
}

// roleAppOffered is the name on a role prompt's row, and whether picking it
// would change anything: the row that is picked already would not.
func roleAppOffered(row *target.Node) (name string, ok bool) {
	var walk func(n *target.Node)
	walk = func(n *target.Node) {
		if n == nil {
			return
		}
		if name == "" && n.ID == controllerIDs+"title" {
			name = strings.TrimSpace(n.Text)
		}
		if n.Checkable {
			ok = !n.Checked && !n.Disabled
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(row)
	return name, ok && name != ""
}

// promptCaller reads the package that started a prompt's activity from dumpsys
// activity activities: launchedFromPackage in the activity's own Hist record.
// up is whether it has one.
func promptCaller(dump, activity string) (app string, up bool) {
	in := false
	for _, line := range strings.Split(dump, "\n") {
		if strings.Contains(line, "* Hist ") {
			in = strings.Contains(line, "."+activity+" ")
			up = up || in
			continue
		}
		if !in {
			continue
		}
		if _, v, ok := strings.Cut(line, "launchedFromPackage="); ok {
			if f := strings.Fields(v); len(f) > 0 && f[0] != "null" {
				return f[0], true
			}
			return "", true
		}
	}
	return "", up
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

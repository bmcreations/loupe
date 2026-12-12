package limrun

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// This file is a strict stand-in for the real `lim` 0.78.0 command line. The
// grammar below was transcribed from `lim <topic>:<verb> --help` of the
// installed CLI, not derived from the provider's own constants, so a flag or
// positional the provider invents is refused here the way oclif refuses it.
// Every provider built with newLimProvider runs its RunCLI through it, and
// strictRun wraps the closures handed to an IOSTarget directly.

type verbSpec struct {
	value  []string // flags that take a value
	bools  []string // boolean flags (--x and --no-x are both accepted)
	posMin int
	posMax int
	// needsID verbs address an existing instance and must say which one.
	needsID bool
	// enums restricts a value flag to the CLI's own list.
	enums map[string][]string
}

var commonValueFlags = []string{"api-key", "workspace"}
var commonBoolFlags = []string{"json", "quiet", "create", "daemon"}

var (
	androidModelEnum = []string{"phone", "tablet", "foldable"}
	androidOSEnum    = []string{"14", "15", "16", "17"}
	iosModelEnum     = []string{"iphone", "iphone-se", "iphone-17e", "iphone-16-pro-max", "ipad-pro-13", "iphone-duo", "ipad", "watch"}
	iosOSEnum        = []string{"17", "18", "26", "27"}
)

var createValue = []string{"label", "hard-timeout", "inactivity-timeout", "region", "jurisdiction", "display-name", "install", "install-md5", "install-launch-mode", "install-asset-name", "install-asset-ttl", "reuse-if-exists-label", "model", "os-version"}
var createBool = []string{"open", "rm", "reuse-if-exists"}

// `lim android create` alone also takes --connect and --daemon: it starts an
// ADB tunnel by default, in a detached background process.
var androidCreateBool = append(slices.Clone(createBool), "connect")

var verbs = map[string]verbSpec{
	"whoami": {},
	"logout": {},

	"android create":  {value: createValue, bools: androidCreateBool, enums: map[string][]string{"model": androidModelEnum, "os-version": androidOSEnum}},
	"android connect": {value: []string{"id", "adb-path"}, bools: []string{"detach"}},
	"android list":    {value: []string{"state", "label-selector", "region"}, bools: []string{"all"}},
	"android get":     {posMax: 1},
	"android delete":  {posMin: 1, posMax: 1},

	"ios create": {value: createValue, bools: createBool, enums: map[string][]string{"model": iosModelEnum, "os-version": iosOSEnum}},
	"ios list":   {value: []string{"state", "label-selector", "region"}, bools: []string{"all"}},
	"ios get":    {posMax: 1},
	"ios delete": {posMin: 1, posMax: 1},

	"ios info":       {value: []string{"id"}, posMax: 1, needsID: true},
	"ios ax tree":    {value: []string{"id", "source", "wait-for-idle-timeout-ms"}, bools: []string{"visible-only"}, needsID: true},
	"ios launch-app": {value: []string{"id", "mode", "env"}, bools: []string{"detach"}, posMin: 1, posMax: 1, needsID: true},
	"ios install":    {value: []string{"id", "md5", "launch-mode", "asset-name", "asset-ttl"}, posMax: 1, needsID: true},
	"ios list-apps":  {value: []string{"id"}, needsID: true},
	"ios screenshot": {value: []string{"id", "format", "size", "display"}, posMin: 1, posMax: 1, needsID: true, enums: map[string][]string{"format": {"jpeg", "png"}, "size": {"scaled", "full"}}},
	"ios tap":        {value: []string{"id", "display"}, posMin: 2, posMax: 2, needsID: true},
	"ios perform":    {value: []string{"action", "file", "timeout", "id", "display"}, needsID: true},
	"ios type":       {value: []string{"id"}, bools: []string{"enter", "require-focus"}, posMin: 1, posMax: 1, needsID: true},
	"ios scroll":     {value: []string{"id", "amount", "momentum", "coordinate"}, posMin: 1, posMax: 1, needsID: true},
	"ios press-key":  {value: []string{"id", "modifier"}, posMin: 1, posMax: 1, needsID: true},
	"ios open-url":   {value: []string{"id"}, posMin: 1, posMax: 1, needsID: true},
}

// limShort maps the short flags the real CLI has to their long names.
var limShort = map[string]string{"f": "file", "d": "detach"}

// validateLim returns why `lim args...` would be refused, or "" if it parses.
func validateLim(args []string) string {
	if len(args) == 0 {
		return "no command"
	}
	// Longest command name first: "ios ax tree" before "ios".
	var spec verbSpec
	var name string
	var rest []string
	for n := 3; n >= 1; n-- {
		if len(args) < n {
			continue
		}
		if s, ok := verbs[strings.Join(args[:n], " ")]; ok {
			spec, name, rest = s, strings.Join(args[:n], " "), args[n:]
			break
		}
	}
	if name == "" {
		return fmt.Sprintf("command not found: %s", strings.Join(args[:min(len(args), 2)], " "))
	}
	known := func(flag string) (isValue, ok bool) {
		if slices.Contains(spec.value, flag) || slices.Contains(commonValueFlags, flag) {
			return true, true
		}
		if slices.Contains(spec.bools, flag) || slices.Contains(commonBoolFlags, flag) {
			return false, true
		}
		return false, false
	}
	var pos []string
	flags := map[string]string{}
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		if a == "--" {
			pos = append(pos, rest[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		var flag, val string
		hasVal := false
		if strings.HasPrefix(a, "--") {
			flag = strings.TrimPrefix(a, "--")
			flag, val, hasVal = strings.Cut(flag, "=")
		} else {
			long, ok := limShort[strings.TrimPrefix(a, "-")]
			if !ok {
				return fmt.Sprintf("%s: nonexistent flag: %s", name, a)
			}
			flag = long
		}
		neg := false
		if strings.HasPrefix(flag, "no-") {
			if _, ok := known(strings.TrimPrefix(flag, "no-")); ok {
				flag, neg = strings.TrimPrefix(flag, "no-"), true
			}
		}
		isValue, ok := known(flag)
		if !ok {
			return fmt.Sprintf("%s: nonexistent flag: %s", name, a)
		}
		if isValue {
			if neg {
				return fmt.Sprintf("%s: --no-%s is not a flag", name, flag)
			}
			if !hasVal {
				if i+1 >= len(rest) {
					return fmt.Sprintf("%s: flag --%s expects a value", name, flag)
				}
				i++
				val = rest[i]
			}
			if allowed, ok := spec.enums[flag]; ok && !slices.Contains(allowed, val) {
				return fmt.Sprintf("%s: expected --%s=%s to be one of: %s", name, flag, val, strings.Join(allowed, ", "))
			}
			flags[flag] = val
		} else {
			if hasVal {
				return fmt.Sprintf("%s: flag --%s does not take a value", name, flag)
			}
			flags[flag] = strconv.FormatBool(!neg)
		}
	}
	if len(pos) > spec.posMax {
		return fmt.Sprintf("%s: unexpected argument: %s", name, pos[spec.posMax])
	}
	if len(pos) < spec.posMin {
		return fmt.Sprintf("%s: missing %d required argument(s)", name, spec.posMin-len(pos))
	}
	if name == "ios tap" {
		// ios/tap.js declares both coordinates as Args.integer.
		for _, p := range pos {
			if _, err := strconv.Atoi(p); err != nil {
				return fmt.Sprintf("ios tap: expected an integer but received: %s", p)
			}
		}
	}
	if name == "android create" && flags["connect"] != "false" {
		// android/create.js defaults connect (and daemon) to true: the CLI
		// would start its own background tunnel beside the one loupe owns.
		return name + ": --connect defaults to true and would start a second ADB tunnel; pass --no-connect"
	}
	if name == "ios launch-app" && flags["detach"] != "true" {
		// ios/launch-app.js streams app logs until the app exits unless
		// --detach is given, so the command never returns for a running app.
		return name + ": without --detach the command streams app logs until the app exits"
	}
	if spec.needsID {
		if flags["id"] == "" {
			return name + ": --id is required here: without it the CLI drives the workspace's last instance"
		}
		if flags["create"] != "false" {
			return name + ": --no-create is required here: a missing instance must not be replaced by a billed one"
		}
	}
	return ""
}

type cliFunc = func(ctx context.Context, env []string, args ...string) ([]byte, error)

// strictRun runs next only for command lines the real CLI would accept. A
// refused line fails the test (even when the caller swallows the error) and
// comes back as an error, like a non-zero exit.
func strictRun(t testing.TB, next cliFunc) cliFunc {
	t.Helper()
	var mu sync.Mutex
	var bad []string
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, b := range bad {
			t.Errorf("lim refused the command line: %s", b)
		}
	})
	return func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if why := validateLim(args); why != "" {
			line := fmt.Sprintf("%v: %s", args, why)
			mu.Lock()
			bad = append(bad, line)
			mu.Unlock()
			return nil, fmt.Errorf("lim: %s", why)
		}
		return next(ctx, env, args...)
	}
}

// The validator itself, against lines taken from the real help output and
// from the old (wrong) provider. A grammar that accepted the old lines would
// make every other test here meaningless.
func TestStrictGrammarRefusesTheOldProviderAndAcceptsTheRealOne(t *testing.T) {
	good := [][]string{
		{"whoami", "--json"},
		{"android", "create", "--json", "--no-open", "--no-connect", "--model", "phone", "--os-version", "15"},
		{"android", "create", "--json", "--no-open", "--no-connect"},
		{"ios", "create", "--json", "--no-open", "--model", "iphone-16-pro-max", "--os-version=26"},
		{"android", "connect", "--id", "and_1", "--no-detach"},
		{"android", "list", "--json", "--all"},
		{"ios", "get", "ios_1", "--json"},
		{"android", "delete", "and_1"},
		{"ios", "ax", "tree", "--json", "--id", "ios_1", "--no-create"},
		{"ios", "tap", "10", "20", "--id", "ios_1", "--no-create"},
		{"ios", "perform", "--id", "ios_1", "--no-create", "-f", "/tmp/a.json", "--json"},
		{"ios", "press-key", "enter", "--id", "ios_1", "--no-create"},
		{"ios", "screenshot", "/tmp/x.png", "--id", "ios_1", "--no-create", "--format", "png", "--size", "full"},
		{"ios", "launch-app", "com.example.app", "--id", "ios_1", "--no-create", "--json", "--detach"},
		{"ios", "install", "/tmp/a.ipa", "--id", "ios_1", "--no-create", "--json"},
	}
	for _, args := range good {
		if why := validateLim(args); why != "" {
			t.Errorf("%v refused: %s", args, why)
		}
	}
	bad := [][]string{
		{"android", "create", "--json", "--no-open"},                             // would start a second, background tunnel
		{"android", "create", "--json", "--no-open", "--connect"},                // same
		{"ios", "create", "--json", "--no-open", "--no-connect"},                 // iOS create has no tunnel flag
		{"ios", "tap", "10", "20.5", "--id", "ios_1", "--no-create"},             // coordinates are integers
		{"ios", "launch-app", "com.example.app", "--id", "ios_1", "--no-create"}, // streams logs until the app exits
		{"catalog", "--json"},                                                       // L1: no such command
		{"android", "create", "--api", "34"},                                        // L2: no --api
		{"android", "create", "--model", "pixel"},                                   // L3: not in the enum
		{"android", "create", "--os-version", "34"},                                 // L2: major version, not API level
		{"ios", "create", "--model", "iphone-15"},                                   // L3
		{"ios", "create", "--os-version", "16"},                                     // L3
		{"ios", "create", "iphone"},                                                 // positional is the Xcode build id
		{"android", "connect", "and_1"},                                             // L4: no positional
		{"android", "connect", "--id", "and_1", "--detach=false"},                   // booleans take no value
		{"android", "delete", "--id", "and_1"},                                      // delete takes a positional
		{"ios", "accessibility", "ios_1", "--json"},                                 // old verb
		{"ios", "launch", "ios_1", "com.example"},                                   // old verb
		{"ios", "tap", "--x", "1", "--y", "2", "--id", "ios_1", "--no-create"},      // old flags
		{"ios", "tap", "-4", "2", "--id", "ios_1", "--no-create"},                   // a negative number is a flag
		{"ios", "swipe", "--id", "ios_1"},                                           // there is no swipe
		{"ios", "type", "hello", "--text-env", "X", "--id", "ios_1", "--no-create"}, // old flag
		{"ios", "tap", "1", "2"},                                                    // no --id
		{"ios", "tap", "1", "2", "--id", "ios_1"},                                   // no --no-create
		{"ios", "screenshot", "/tmp/x.png", "--id", "i", "--no-create", "--size", "native"},
		{"ios", "perform", "--id", "ios_1", "--no-create", "--file"},
	}
	for _, args := range bad {
		if why := validateLim(args); why == "" {
			t.Errorf("%v accepted, want refused", args)
		}
	}
}

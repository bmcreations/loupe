package argent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUDID   = "A1B2C3D4-E5F6-4789-ABCD-0123456789AB"
	testUDID2  = "11111111-2222-4333-8444-555555555555"
	testAPIKey = "ak_argent_super_secret_987654321"
)

// notLoggedIn and loggedIn are `status --json` replies. The real shape is not
// documented; these use the first spelling parseStatusLogin knows.
const (
	notLoggedIn = `{"logged_in":false}`
	loggedIn    = `{"logged_in":true,"email":"dev@example.com"}`
)

type cliCall struct {
	Bin  string
	Env  []string
	Args []string
}

func (c cliCall) envVal(key string) string {
	prefix := key + "="
	for _, kv := range c.Env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}

// fakeCLI stands in for argent-cloud. Before the handler sees a call, the
// call must parse under the real CLI's grammar (validateArgv): a command,
// flag or argument that argent-cloud 1.8.0 does not have is answered with the
// exit-2 usage error the real binary gives, the handler is skipped, and the
// test fails at cleanup. A provider that still speaks the old `cloud ...`
// dialect therefore fails every test that reaches the CLI.
type fakeCLI struct {
	mu         sync.Mutex
	calls      []cliCall
	violations []string
	handler    func(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error)
	// daemon answers status, login and list the way the real CLI daemon does:
	// one login, shared, kept until it is logged out. Tests that need their own
	// status answers set it to nil.
	daemon *fakeDaemon
}

// fakeDaemon is the argent-cloud background daemon: it holds one login and
// answers `status`, `login` and `list` from it. Each API key is its own
// account unless accounts maps it to a shared one. The fake has no `logout`:
// the grammar check refuses it, so a provider that calls it fails the test.
type fakeDaemon struct {
	mu       sync.Mutex
	key      string // the key the daemon is signed in with, "" when signed out
	accounts map[string]string
	leases   map[string]string // lease ID -> account that holds it
	logins   int
	// violations are calls the real daemon would not make sense of, such as a
	// login over an existing login.
	violations []string
}

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{accounts: map[string]string{}, leases: map[string]string{}}
}

func (d *fakeDaemon) accountOf(key string) string {
	if a, ok := d.accounts[key]; ok {
		return a
	}
	return "acct-" + key
}

// loginAs signs the daemon in directly, as a user running `argent-cloud login`.
func (d *fakeDaemon) loginAs(key string) {
	d.mu.Lock()
	d.key = key
	d.mu.Unlock()
}

// logOut signs the daemon out, as an idle timeout or a restart does.
func (d *fakeDaemon) logOut() {
	d.mu.Lock()
	d.key = ""
	d.mu.Unlock()
}

// hold records that account (the account of key) holds lease.
func (d *fakeDaemon) hold(leaseID, key string) {
	d.mu.Lock()
	d.leases[leaseID] = d.accountOf(key)
	d.mu.Unlock()
}

func (d *fakeDaemon) loggedInKey() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.key
}

func (d *fakeDaemon) loginCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.logins
}

// canRelease is what the real CLI enforces: the login's account holds the lease.
func (d *fakeDaemon) canRelease(leaseID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	acct, held := d.leases[leaseID]
	return d.key != "" && (!held || acct == d.accountOf(d.key))
}

// handle answers the commands the daemon owns; ok is false for the rest.
func (d *fakeDaemon) handle(env []string, args ...string) (out []byte, err error, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case isStatus(args):
		if d.key == "" {
			return []byte(notLoggedIn), nil, true
		}
		// The shape of the loggedIn fixture, with the account in `email`.
		return []byte(`{"logged_in":true,"email":"` + d.accountOf(d.key) + `@example.com"}`), nil, true
	case isLogin(args):
		key := ""
		for _, name := range keyEnvNames {
			if v := (cliCall{Env: env}).envVal(name); v != "" {
				key = v
				break
			}
		}
		if key == "" {
			return nil, errors.New("exit status 1"), true
		}
		if d.key != "" {
			d.violations = append(d.violations, "login over an existing login")
		}
		d.key = key
		d.logins++
		return []byte(`{}`), nil, true
	case isList(args):
		if d.key == "" {
			return nil, errors.New("exit status 1"), true
		}
		var held []string
		for id, acct := range d.leases {
			if acct == d.accountOf(d.key) {
				held = append(held, `{"lease_id":"`+id+`","mine":true}`)
			}
		}
		return []byte(`{"leases":[` + strings.Join(held, ",") + `]}`), nil, true
	}
	return nil, nil, false
}

// newFakeCLI returns a strict fake and fails t if any call broke the grammar.
func newFakeCLI(t *testing.T, h func(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error)) *fakeCLI {
	t.Helper()
	f := &fakeCLI{handler: h, daemon: newFakeDaemon()}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.daemon != nil {
			f.daemon.mu.Lock()
			f.violations = append(f.violations, f.daemon.violations...)
			f.daemon.mu.Unlock()
		}
		if len(f.violations) > 0 {
			t.Errorf("calls the real argent-cloud would reject:\n  %s", strings.Join(f.violations, "\n  "))
		}
	})
	return f
}

func (f *fakeCLI) run(ctx context.Context, bin string, env []string, args ...string) ([]byte, []byte, error) {
	call := cliCall{
		Bin:  bin,
		Env:  append([]string(nil), env...),
		Args: append([]string(nil), args...),
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	h := f.handler
	d := f.daemon
	f.mu.Unlock()
	if err := validateArgv(args); err != nil {
		f.mu.Lock()
		f.violations = append(f.violations, strings.Join(args, " ")+": "+err.Error())
		f.mu.Unlock()
		return nil, []byte("error: " + err.Error() + "\n\nFor more information, try '--help'."), errors.New("exit status 2")
	}
	if d != nil {
		if out, err, ok := d.handle(env, args...); ok {
			if err != nil {
				return nil, []byte("error: " + err.Error()), err
			}
			return out, nil, nil
		}
	}
	if h == nil {
		return nil, nil, errors.New("unexpected CLI call: " + strings.Join(args, " "))
	}
	return h(ctx, bin, env, args...)
}

func (f *fakeCLI) snapshot() []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cliCall(nil), f.calls...)
}

// count returns how many recorded calls match.
func (f *fakeCLI) count(match func(args []string) bool) int {
	n := 0
	for _, c := range f.snapshot() {
		if match(c.Args) {
			n++
		}
	}
	return n
}

// argSpec is one command's grammar: its flags (true: takes a value) and how
// many positionals it takes.
type argSpec struct {
	flags          map[string]bool
	minPos, maxPos int
}

func parseArgs(args []string, s argSpec) (pos []string, vals map[string]string, err error) {
	vals = map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			takes, ok := s.flags[a]
			if !ok {
				return nil, nil, fmt.Errorf("unexpected argument '%s' found", a)
			}
			if takes {
				if i+1 >= len(args) {
					return nil, nil, fmt.Errorf("a value is required for '%s'", a)
				}
				i++
				vals[a] = args[i]
			} else {
				vals[a] = ""
			}
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) < s.minPos {
		return nil, nil, fmt.Errorf("%d required argument(s) not provided", s.minPos-len(pos))
	}
	if len(pos) > s.maxPos {
		return nil, nil, fmt.Errorf("unexpected argument '%s' found", pos[s.maxPos])
	}
	return pos, vals, nil
}

func unit(s string) error {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || f > 1 {
		return fmt.Errorf("coordinate '%s' is not a number from 0 to 1", s)
	}
	return nil
}

// validateArgv checks argv against the subset of argent-cloud 1.8.0's grammar
// that loupe uses (cli-contracts/argent.md). Anything else is an error.
func validateArgv(args []string) error {
	if len(args) == 0 {
		return errors.New("a subcommand is required")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "--version":
		if len(rest) != 0 {
			return errors.New("unexpected argument after --version")
		}
	case "status", "configs":
		_, _, err := parseArgs(rest, argSpec{flags: map[string]bool{"--json": false}})
		return err
	case "login":
		_, _, err := parseArgs(rest, argSpec{flags: map[string]bool{"--api-key": false}, maxPos: 1})
		return err
	case "acquire":
		_, v, err := parseArgs(rest, argSpec{flags: map[string]bool{"--platform": true, "--device": true, "--api-level": true, "--timeout": true, "--no-wait": false, "--json": false}})
		if err != nil {
			return err
		}
		if p, ok := v["--platform"]; ok && p != "ios" && p != "android" {
			return fmt.Errorf("invalid value '%s' for '--platform'", p)
		}
		if (v["--device"] != "" || v["--api-level"] != "") && v["--platform"] != "android" {
			return errors.New("Android selector on iOS")
		}
		if s, ok := v["--timeout"]; ok {
			if _, err := strconv.Atoi(s); err != nil {
				return fmt.Errorf("invalid value '%s' for '--timeout'", s)
			}
		}
	case "release":
		_, _, err := parseArgs(rest, argSpec{flags: map[string]bool{"--lease": true, "--all": false, "--json": false}})
		return err
	case "keepalive":
		_, _, err := parseArgs(rest, argSpec{maxPos: 1})
		return err
	case "list":
		_, _, err := parseArgs(rest, argSpec{flags: map[string]bool{"--json": false}})
		return err
	case "input":
		return validateInput(rest)
	case "simctl":
		return validateSimctl(rest)
	default:
		return fmt.Errorf("unrecognized subcommand '%s'", cmd)
	}
	return nil
}

func validateInput(rest []string) error {
	if len(rest) == 0 {
		return errors.New("an input subcommand is required")
	}
	sub, rest := rest[0], rest[1:]
	switch sub {
	case "tap":
		pos, _, err := parseArgs(rest, argSpec{flags: map[string]bool{"--click-count": true}, minPos: 3, maxPos: 3})
		if err != nil {
			return err
		}
		if !ValidUDID(pos[0]) {
			return fmt.Errorf("'%s' is not a UDID", pos[0])
		}
		for _, c := range pos[1:] {
			if err := unit(c); err != nil {
				return err
			}
		}
	case "swipe":
		pos, v, err := parseArgs(rest, argSpec{flags: map[string]bool{"--duration-ms": true, "--no-momentum": false}, minPos: 5, maxPos: 5})
		if err != nil {
			return err
		}
		if !ValidUDID(pos[0]) {
			return fmt.Errorf("'%s' is not a UDID", pos[0])
		}
		for _, c := range pos[1:] {
			if err := unit(c); err != nil {
				return err
			}
		}
		if s, ok := v["--duration-ms"]; ok {
			n, err := strconv.Atoi(s)
			if err != nil || n < 0 || n > 10000 {
				return fmt.Errorf("--duration-ms '%s' is not 0..10000", s)
			}
		}
	default:
		return fmt.Errorf("unrecognized input subcommand '%s'", sub)
	}
	return nil
}

func validateSimctl(rest []string) error {
	if len(rest) == 0 {
		return errors.New("a simctl subcommand is required")
	}
	need := func(n int, udidAt int) error {
		if len(rest) != n {
			return fmt.Errorf("simctl %s takes %d arguments", rest[0], n-1)
		}
		if udidAt > 0 && !ValidUDID(rest[udidAt]) {
			return fmt.Errorf("'%s' is not a UDID", rest[udidAt])
		}
		return nil
	}
	switch rest[0] {
	case "list":
		if !slices.Equal(rest, []string{"list", "devices", "-j"}) {
			return errors.New("only `simctl list devices -j` is known")
		}
	case "bootstatus":
		if err := need(3, 1); err != nil {
			return err
		}
		if rest[2] != "-b" {
			return errors.New("bootstatus takes <udid> -b")
		}
	case "install", "launch", "openurl", "terminate":
		return need(3, 1)
	case "io":
		if err := need(4, 1); err != nil {
			return err
		}
		if rest[2] != "screenshot" {
			return fmt.Errorf("unknown io operation '%s'", rest[2])
		}
	default:
		return fmt.Errorf("unrecognized simctl subcommand '%s'", rest[0])
	}
	return nil
}

// Argument matchers over argv, in the real grammar.

func isStatus(a []string) bool { return len(a) > 0 && a[0] == "status" }
func isLogin(a []string) bool  { return len(a) > 0 && a[0] == "login" }
func isAcquire(a []string) bool {
	return len(a) > 0 && a[0] == "acquire"
}
func isRelease(a []string) bool { return len(a) > 0 && a[0] == "release" }
func isBootstatus(a []string) bool {
	return len(a) > 1 && a[0] == "simctl" && a[1] == "bootstatus"
}
func isSimList(a []string) bool {
	return len(a) > 1 && a[0] == "simctl" && a[1] == "list"
}
func isList(a []string) bool      { return len(a) > 0 && a[0] == "list" }
func isKeepalive(a []string) bool { return len(a) > 0 && a[0] == "keepalive" }

// releaseOf returns the lease a `release --lease <id>` call names, or "".
func releaseOf(a []string) string {
	if !isRelease(a) {
		return ""
	}
	return argValue(a, "--lease")
}

// argValue returns the value after flag, or "".
func argValue(args []string, flag string) string {
	i := slices.Index(args, flag)
	if i < 0 || i+1 >= len(args) {
		return ""
	}
	return args[i+1]
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// writeScreenshot is the fake's answer to the screenshot call: the real CLI
// writes the PNG to the path it was given.
func writeScreenshot(args []string, data []byte) error {
	return os.WriteFile(args[len(args)-1], data, 0o600)
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestFakeCLIRejectsOldGrammar pins the fake itself: every call the old
// provider made, and the commands the old brief assumed, must be refused.
func TestFakeCLIRejectsOldGrammar(t *testing.T) {
	bad := [][]string{
		{"cloud", "acquire", "--json"},
		{"cloud", "simctl", "list", "devices", "available", "-j"},
		{"auth", "status"},
		{"acquire", "--platform", "ios", "--model", "iPhone 16"},
		{"acquire", "--platform", "ios", "--device", "pixel_10"},
		{"acquire", "--os-version", "18.2"},
		{"acquire", "--udid", testUDID},
		{"acquire", "--scope", "team"},
		{"release", "lease-1"},
		{"cloud", "release", "lease-1"},
		{"input", "text", testUDID, "hi"},
		{"input", "key", testUDID, "return"},
		{"accessibility", testUDID},
		{"input", "tap", testUDID, "120", "300"},
		{"input", "tap", testUDID, "-0.1", "0.5"},
		{"input", "swipe", testUDID, "0.1", "0.2", "0.3", "0.4", "--duration-ms", "20000"},
		{"simctl", "boot", testUDID},
		{"list", "--udid", testUDID},
	}
	for _, args := range bad {
		if err := validateArgv(args); err == nil {
			t.Errorf("validateArgv(%v) accepted a call the real CLI rejects", args)
		}
	}
	good := [][]string{
		{"--version"},
		{"status", "--json"},
		{"login", "--api-key"},
		acquireArgs(),
		{"configs", "--json"},
		{"acquire", "--platform", "android", "--json", "--device", "pixel_10", "--api-level", "37"},
		{"release", "--lease", "lease-1", "--json"},
		{"keepalive"},
		{"list", "--json"},
		{"input", "tap", testUDID, "0.50000", "0.25000"},
		{"input", "swipe", testUDID, "0.1", "0.2", "0.3", "0.4", "--duration-ms", "300"},
		{"simctl", "list", "devices", "-j"},
		{"simctl", "bootstatus", testUDID, "-b"},
		{"simctl", "io", testUDID, "screenshot", "/tmp/x.png"},
	}
	for _, args := range good {
		if err := validateArgv(args); err != nil {
			t.Errorf("validateArgv(%v) = %v, want ok", args, err)
		}
	}
	f := &fakeCLI{}
	if _, stderr, err := f.run(context.Background(), "x", nil, "cloud", "acquire"); err == nil || !strings.Contains(string(stderr), "unrecognized") {
		t.Fatalf("fake answered an old-grammar call with %v / %q", err, stderr)
	}
	if len(f.violations) != 1 {
		t.Fatalf("violation not recorded: %v", f.violations)
	}
}

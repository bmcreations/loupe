package browserstack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeCLI stands in for the real `browserstack` binary's `device-tunnel`
// subcommand. It enforces the grammar printed by the real CLI's
// `device-tunnel --help` (v1.29.0): every command is `device-tunnel <command>`,
// each command takes only its documented flags, `--device-id` and
// `--device-name` are mutually exclusive, and a plain `stop` stops the
// orchestrator. Anything else is rejected the way the real CLI rejects it
// (error text, non-zero exit) and also fails the test, so a driver that drifts
// from the real grammar cannot pass by luck.
//
// Behaviour that is only known from documentation, not from a live account
// (the connect banner, status wording, devices --json fields), is isolated in
// the printers below.

type fakeDevice struct {
	udid, model, osVersion string
}

func (d fakeDevice) name() string { return d.model + "-" + d.osVersion }

type cliCall struct {
	op   string // "run" or "start"
	args []string
	env  []string
}

func (c cliCall) cmd() string {
	if len(c.args) >= 2 && c.args[0] == "device-tunnel" {
		return c.args[1]
	}
	return strings.Join(c.args, " ")
}

func (c cliCall) has(flag string) bool { return slices.Contains(c.args, flag) }

func (c cliCall) value(flag string) string {
	for i, a := range c.args {
		if a == flag && i+1 < len(c.args) {
			return c.args[i+1]
		}
	}
	return ""
}

var (
	valueFlags = map[string][]string{
		"start":        {"--username", "--access-key", "--auth-key", "--orchestrator-port", "--base-port", "--log-level", "--environment", "--system-auth", "--config", "--local-identifier", "--device-id", "--device-name", "--platform"},
		"stop":         {"--device-id", "--device-name", "--platform", "--session-id"},
		"connect":      {"--device-id", "--device-name", "--platform", "--session-id"},
		"disconnect":   {"--device-id", "--device-name", "--platform", "--session-id"},
		"status":       {"--orchestrator-port"},
		"devices":      {"--platform"},
		"plans":        nil,
		"sessions":     nil,
		"list-tunnels": nil,
	}
	boolFlags = map[string][]string{
		"start":        {"--verbose", "-v", "--preserve-local", "--interactive", "-i", "--enable-ios"},
		"stop":         nil,
		"connect":      nil,
		"disconnect":   nil,
		"status":       {"--verbose", "-v"},
		"devices":      {"--json"},
		"plans":        {"--json"},
		"sessions":     {"--json"},
		"list-tunnels": nil,
	}
)

type fakeCLI struct {
	t *testing.T

	mu       sync.Mutex
	calls    []cliCall
	devices  []fakeDevice
	orchOn   bool
	sessions map[string]string // udid -> remote session id
	ports    map[string]string // udid -> local tunnel port
	stopped  []string          // "udid/sessionID" for every successful device stop
	nextSess int
	nextPort int

	procs []*fakeProcess // every process Start returned

	// behaviour switches
	oneShot           bool   // connect prints its banner and exits instead of staying attached
	omitPort          bool   // banner has no Local Port line (list-tunnels has it)
	omitDeviceID      bool   // banner and failed-connect output name no device ID
	expireOnReconnect bool   // connect on a connected device hands out a new session
	failAfterSession  bool   // connect prints session and device, then fails
	failBeforeBanner  string // connect prints this and fails without a session
	connectText       string // connect fails with this text and no session
	stopText          string // stop fails with this text
	orchStartText     string // start fails with this text
	devicesNeedOrch   bool   // devices fails unless the orchestrator is up
	devicesText       string // devices fails with this text
	// report receives grammar violations instead of t.Errorf, for the test
	// that proves the fake rejects what the real CLI rejects.
	report func(string)
}

func newFakeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	return &fakeCLI{
		t: t,
		devices: []fakeDevice{
			{"R5CT12345", "Samsung Galaxy S23", "13.0"},
			{"PX8-UDID", "Google Pixel 8", "14.0"},
		},
		sessions: map[string]string{},
		ports:    map[string]string{},
		nextPort: 12345,
	}
}

func (f *fakeCLI) record(op string, args, env []string) cliCall {
	c := cliCall{op: op, args: slices.Clone(args), env: slices.Clone(env)}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	return c
}

func (f *fakeCLI) callsFor(cmd string) []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []cliCall
	for _, c := range f.calls {
		if c.cmd() == cmd {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeCLI) allCalls() []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeCLI) stopCalls() []cliCall { return f.callsFor("stop") }

func (f *fakeCLI) isOrchOn() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orchOn
}

func (f *fakeCLI) stoppedDevices() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stopped)
}

func (f *fakeCLI) bad(format string, a ...any) error {
	msg := fmt.Sprintf(format, a...)
	if f.report != nil {
		f.report(msg)
		return fmt.Errorf("%s", msg)
	}
	f.t.Helper()
	f.t.Errorf("fake CLI: %s", msg)
	return fmt.Errorf("%s", msg)
}

// parse validates args against the real grammar. A violation is reported as
// the text the CLI would print.
func (f *fakeCLI) parse(c cliCall) (cmd string, flags map[string]string, errText string) {
	args := c.args
	if len(args) == 1 && args[0] == "version" {
		return "version", nil, ""
	}
	if len(args) < 2 || args[0] != "device-tunnel" {
		_ = f.bad("not a device-tunnel invocation: %q (the binary does not dispatch on its own name)", args)
		return "", nil, "Unknown command: " + strings.Join(args, " ")
	}
	cmd = args[1]
	vals := valueFlags[cmd]
	if _, known := valueFlags[cmd]; !known {
		_ = f.bad("unknown subcommand %q", cmd)
		return "", nil, "Unknown device-tunnel command: " + cmd
	}
	bools := boolFlags[cmd]
	flags = map[string]string{}
	rest := args[2:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case slices.Contains(vals, a):
			if i+1 >= len(rest) || strings.HasPrefix(rest[i+1], "--") {
				_ = f.bad("%s %s needs a value", cmd, a)
				return "", nil, "error: option '" + a + " <value>' argument missing"
			}
			flags[a] = rest[i+1]
			i++
		case slices.Contains(bools, a):
			flags[a] = "true"
		default:
			_ = f.bad("%s does not take %q", cmd, a)
			return "", nil, "error: unknown option '" + a + "'"
		}
	}
	if flags["--device-id"] != "" && flags["--device-name"] != "" {
		_ = f.bad("%s: --device-id and --device-name are mutually exclusive", cmd)
		return "", nil, "error: --device-id and --device-name are mutually exclusive"
	}
	for _, fl := range []string{"--device-id", "--device-name"} {
		if strings.Contains(flags[fl], ",") && (cmd == "connect" || cmd == "stop" || cmd == "disconnect") {
			// Comma lists are legal CLI input, but loupe tracks one device per
			// session: a driver that sends one has let a selector through.
			_ = f.bad("%s %s carries a comma list %q", cmd, fl, flags[fl])
		}
	}
	// Credentials are environment only, and always present.
	if _, ok := flags["--username"]; ok {
		_ = f.bad("credentials passed as an argument")
	}
	if _, ok := flags["--access-key"]; ok {
		_ = f.bad("credentials passed as an argument")
	}
	envOK := 0
	for _, kv := range c.env {
		if strings.HasPrefix(kv, EnvUsername+"=") || strings.HasPrefix(kv, EnvAccessKey+"=") {
			envOK++
		}
	}
	if envOK != 2 {
		_ = f.bad("%s ran without both BROWSERSTACK_USERNAME and BROWSERSTACK_ACCESS_KEY in its environment", cmd)
	}
	return cmd, flags, ""
}

// resolve finds the device a connect/disconnect/stop names.
func (f *fakeCLI) resolve(flags map[string]string) (fakeDevice, bool) {
	for _, d := range f.devices {
		if id := flags["--device-id"]; id != "" && d.udid == id {
			return d, true
		}
		if n := flags["--device-name"]; n != "" && d.name() == n {
			return d, true
		}
	}
	if sid := flags["--session-id"]; sid != "" {
		for udid, s := range f.sessions {
			if s == sid {
				for _, d := range f.devices {
					if d.udid == udid {
						return d, true
					}
				}
			}
		}
	}
	return fakeDevice{}, false
}

// resolveFree is resolve for a connect: a device name that matches several
// units lands on one nobody is connected to, as a lab pool does.
func (f *fakeCLI) resolveFree(flags map[string]string) (fakeDevice, bool) {
	if n := flags["--device-name"]; n != "" && flags["--device-id"] == "" {
		for _, d := range f.devices {
			if _, busy := f.sessions[d.udid]; !busy && d.name() == n {
				return d, true
			}
		}
	}
	return f.resolve(flags)
}

// deviceIDLine is the banner's hardware ID line, empty when the CLI version
// under test does not print one.
func (f *fakeCLI) deviceIDLine(d fakeDevice) string {
	if f.omitDeviceID {
		return ""
	}
	return "Device ID: " + d.udid + "\n"
}

type cliResult struct {
	stdout string
	stderr string
	fail   bool
	hold   bool // a long-running command that stays attached after printing
	onStop func()
}

func (f *fakeCLI) exec(c cliCall) cliResult {
	cmd, flags, errText := f.parse(c)
	if errText != "" {
		return cliResult{stderr: errText + "\n", fail: true}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch cmd {
	case "version":
		return cliResult{stdout: "1.29.0\n"}

	case "status":
		if p := flags["--orchestrator-port"]; p != "" && p != "8080" {
			f.t.Errorf("fake CLI: status asked about port %s, loupe starts the orchestrator on 8080", p)
		}
		if f.orchOn {
			return cliResult{stdout: "Orchestrator is running on port 8080\n"}
		}
		return cliResult{stdout: "Orchestrator is not running\n", fail: true}

	case "start":
		if f.orchStartText != "" {
			return cliResult{stderr: f.orchStartText + "\n", fail: true}
		}
		if p := flags["--orchestrator-port"]; p != "" && p != "8080" {
			f.t.Errorf("fake CLI: start on port %s, want 8080", p)
		}
		f.orchOn = true
		return cliResult{stdout: "Orchestrator started on port 8080\n", hold: true, onStop: func() {
			f.mu.Lock()
			f.orchOn = false
			f.mu.Unlock()
		}}

	case "stop":
		if len(flags) == 0 {
			// The captured help says a plain `stop` stops the orchestrator and
			// every session on it.
			udids := make([]string, 0, len(f.sessions))
			for udid := range f.sessions {
				udids = append(udids, udid)
			}
			sort.Strings(udids)
			for _, udid := range udids {
				f.stopped = append(f.stopped, udid+"/"+f.sessions[udid])
				delete(f.sessions, udid)
				delete(f.ports, udid)
			}
			f.orchOn = false
			return cliResult{stdout: "Orchestrator stopped\n"}
		}
		if !f.orchOn {
			return cliResult{stderr: "Error: orchestrator is not running\n", fail: true}
		}
		if f.stopText != "" {
			return cliResult{stderr: f.stopText + "\n", fail: true}
		}
		dev, ok := f.resolve(flags)
		if !ok {
			return cliResult{stderr: "Error: device not found\n", fail: true}
		}
		sid, active := f.sessions[dev.udid]
		if !active {
			return cliResult{stderr: "Error: no active session found for device " + dev.udid + "\n", fail: true}
		}
		delete(f.sessions, dev.udid)
		delete(f.ports, dev.udid)
		f.stopped = append(f.stopped, dev.udid+"/"+sid)
		return cliResult{stdout: "Stopped session " + sid + " on " + dev.udid + "\n"}

	case "disconnect":
		if !f.orchOn {
			return cliResult{stderr: "Error: orchestrator is not running\n", fail: true}
		}
		dev, ok := f.resolve(flags)
		if !ok {
			return cliResult{stderr: "Error: device not found\n", fail: true}
		}
		if _, up := f.ports[dev.udid]; !up {
			return cliResult{stderr: "Error: no active tunnel for device " + dev.udid + "\n", fail: true}
		}
		delete(f.ports, dev.udid)
		return cliResult{stdout: "Disconnected " + dev.udid + "\n"}

	case "connect":
		if !f.orchOn {
			return cliResult{stderr: "Error: orchestrator is not running. Start it with `device-tunnel start`\n", fail: true}
		}
		if f.connectText != "" {
			return cliResult{stderr: f.connectText + "\n", fail: true}
		}
		if f.failBeforeBanner != "" {
			return cliResult{stderr: f.failBeforeBanner + "\n", fail: true}
		}
		dev, ok := f.resolveFree(flags)
		if !ok {
			return cliResult{stderr: "Error: device not found\n", fail: true}
		}
		sid, active := f.sessions[dev.udid]
		if !active || f.expireOnReconnect {
			f.nextSess++
			sid = fmt.Sprintf("sess-%d", f.nextSess)
			f.sessions[dev.udid] = sid
		}
		port, up := f.ports[dev.udid]
		if !up {
			port = strconv.Itoa(f.nextPort)
			f.nextPort++
			f.ports[dev.udid] = port
		}
		if f.failAfterSession {
			return cliResult{
				stdout: f.deviceIDLine(dev) + "Session ID: " + sid + "\n",
				stderr: "Error: adb forward failed\n",
				fail:   true,
			}
		}
		banner := "TUNNEL CONNECTED SUCCESSFULLY\n" +
			"Device: " + dev.model + "\n" +
			f.deviceIDLine(dev) +
			"Build ID: build-" + strconv.Itoa(f.nextSess) + "\n" +
			"Session ID: " + sid + "\n"
		if !f.omitPort {
			banner += "Local Port: localhost:" + port + "\n"
		}
		return cliResult{stdout: banner, hold: !f.oneShot && !f.omitPort}

	case "list-tunnels":
		var b strings.Builder
		for _, d := range f.devices {
			if port, up := f.ports[d.udid]; up {
				fmt.Fprintf(&b, "%s  %s  session %s  localhost:%s\n", d.udid, d.model, f.sessions[d.udid], port)
			}
		}
		if b.Len() == 0 {
			b.WriteString("No active tunnels\n")
		}
		return cliResult{stdout: b.String()}

	case "devices":
		if f.devicesText != "" {
			return cliResult{stderr: f.devicesText + "\n", fail: true}
		}
		if f.devicesNeedOrch && !f.orchOn {
			return cliResult{stderr: "Error: orchestrator is not running\n", fail: true}
		}
		type row struct {
			DeviceID  string `json:"device_id"`
			Name      string `json:"name"`
			OS        string `json:"os"`
			OSVersion string `json:"os_version"`
			Status    string `json:"status"`
		}
		var rows []row
		for _, d := range f.devices {
			rows = append(rows, row{d.udid, d.name(), "android", d.osVersion, "available"})
		}
		raw, _ := json.Marshal(map[string]any{"devices": rows})
		return cliResult{stdout: string(raw) + "\n"}

	case "plans", "sessions":
		return cliResult{stdout: "[]\n"}
	}
	f.t.Errorf("fake CLI: unhandled command %q", cmd)
	return cliResult{stderr: "unhandled\n", fail: true}
}

type exitError struct{ code int }

func (e exitError) Error() string { return "exit status " + strconv.Itoa(e.code) }

func (f *fakeCLI) Run(_ context.Context, _ string, args []string, env []string) ([]byte, []byte, error) {
	res := f.exec(f.record("run", args, env))
	if res.fail {
		return []byte(res.stdout), []byte(res.stderr), exitError{1}
	}
	return []byte(res.stdout), []byte(res.stderr), nil
}

func (f *fakeCLI) Start(_ context.Context, _ string, args []string, env []string) (Process, error) {
	res := f.exec(f.record("start", args, env))
	p := newFakeProcess()
	p.onStop = res.onStop
	f.mu.Lock()
	f.procs = append(f.procs, p)
	f.mu.Unlock()
	go func() {
		_, _ = io.WriteString(p.stdoutW, res.stdout)
		_, _ = io.WriteString(p.stderrW, res.stderr)
		if res.hold {
			return // stays attached until Stop
		}
		if res.fail {
			p.finish(exitError{1})
			return
		}
		p.finish(nil)
	}()
	return p, nil
}

// expire drops the remote session of a device behind loupe's back, as
// BrowserStack does when a session times out.
func (f *fakeCLI) expire(udid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, udid)
	delete(f.ports, udid)
}

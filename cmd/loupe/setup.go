package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

const (
	setupDocs = "https://github.com/bmcreations/loupe/blob/main/docs/getting-started.md"
	// servicePort is where the Homebrew service listens (.goreleaser.yaml),
	// so starting it only helps a -url on this port.
	servicePort = "18456"
)

// setup is one run of `loupe setup`. The funcs are the machine it runs on,
// which tests replace.
type setup struct {
	c   *adminClient
	in  *bufio.Reader
	out io.Writer
	// ask is false for -check and without a terminal: nothing is changed.
	ask        bool
	goos       string
	port       string // where the Homebrew service listens
	loupe      string // absolute command for hosts that do not inherit PATH
	codeConfig string // VS Code's default profile
	// token finds the master token, which a first start of the service writes.
	token func() (string, error)
	// look is exec.LookPath, run runs a command on this terminal, and output
	// runs one quietly and answers its stdout.
	look      func(string) (string, error)
	installed func(string) bool
	run       func(argv ...string) error
	output    func(argv ...string) ([]byte, error)

	poll        time.Duration // between looks at the server
	startWait   time.Duration // for a started service to answer
	installWait time.Duration // for the server's Android install
}

// runSetup is `loupe setup`: a client of the running server that lists what a
// new install still needs, and offers to run the command for each.
func runSetup(args []string) int {
	fs := flag.NewFlagSet("loupe setup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		addr  = fs.String("url", "https://localhost:"+servicePort, "the loupe server, on this machine")
		token = fs.String("token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
		check = fs.Bool("check", false, "change nothing: list what is there, and exit 1 if the service is down or no platform works")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "loupe setup: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	c, err := newSetupClient(*addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe setup:", err)
		return 2
	}
	// The commands it runs change this machine, so a server elsewhere would
	// be checked and never fixed.
	if !c.loopback() {
		fmt.Fprintln(os.Stderr, "loupe setup: -url must be a loopback address; run it on the machine loupe runs on")
		return 2
	}
	// Listing iOS runtimes asks simctl, which can be slow the first time.
	c.http.Timeout = time.Minute
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe setup:", err)
		return 1
	}
	s := &setup{
		loupe: exe,
		c:     c, in: bufio.NewReader(os.Stdin), out: os.Stdout,
		ask:   !*check && canAnswer(os.Stdin),
		goos:  runtime.GOOS,
		port:  servicePort,
		token: func() (string, error) { return mcpToken(*token) },
		look:  exec.LookPath,
		installed: func(name string) bool {
			if runtime.GOOS != "darwin" {
				return false
			}
			for _, dir := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
				if _, err := os.Stat(filepath.Join(dir, name+".app")); err == nil {
					return true
				}
			}
			return false
		},
		run: func(argv ...string) error {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			return cmd.Run()
		},
		output: func(argv ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			// A grandchild holding stdout must not outlast the timeout.
			cmd.WaitDelay = time.Second
			return cmd.Output()
		},
		poll: 500 * time.Millisecond, startWait: 30 * time.Second, installWait: 20 * time.Minute,
	}
	if dir, err := os.UserConfigDir(); err == nil {
		s.codeConfig = filepath.Join(dir, "Code", "User", "mcp.json")
	}
	return s.all()
}

// canAnswer reports whether someone may be typing on f. /dev/null is a
// character device too, so isTerminal alone takes a launchd job for a person.
func canAnswer(f *os.File) bool {
	st, err := f.Stat()
	null, nullErr := os.Stat(os.DevNull)
	return err == nil && isTerminal(f) && (nullErr != nil || !os.SameFile(st, null))
}

// all runs every step and answers the exit status: 0 when the service answers
// and at least one platform works.
func (s *setup) all() int {
	if !s.service() {
		return 1
	}
	android := s.android()
	ios := s.ios()
	s.hosts()
	fmt.Fprintf(s.out, "\nTo use loupe from a phone, see %s\n", setupDocs)
	if s.ask {
		s.browser()
	}
	if !android && !ios {
		return 1
	}
	return 0
}

func (s *setup) row(mark, name, format string, a ...any) {
	fmt.Fprintf(s.out, "%s %-13s %s\n", mark, name, fmt.Sprintf(format, a...))
}

func (s *setup) note(format string, a ...any) {
	fmt.Fprintf(s.out, "%-15s %s\n", "", fmt.Sprintf(format, a...))
}

// offer prints cmds and, when asking is on, runs them if the answer is yes.
// It reports whether they all ran.
func (s *setup) offer(question string, yes bool, cmds ...[]string) bool {
	for i, argv := range cmds {
		label := "     "
		if i == 0 {
			label = "Runs:"
			if !s.ask {
				label = "Fix: "
			}
		}
		words := make([]string, len(argv))
		for i, arg := range argv {
			words[i] = quoteSetupArg(arg)
		}
		s.note("%s %s", label, strings.Join(words, " "))
	}
	if !s.confirm(question, yes) {
		return false
	}
	for _, argv := range cmds {
		if err := s.run(argv...); err != nil {
			s.note("%s: %v", strings.Join(argv, " "), err)
			return false
		}
	}
	return true
}

// confirm asks a yes or no question; Enter takes the default. Input that has
// ended is a no, whatever the default.
func (s *setup) confirm(question string, yes bool) bool {
	if !s.ask {
		return false
	}
	hint := "[y/N]"
	if yes {
		hint = "[Y/n]"
	}
	for {
		fmt.Fprintf(s.out, "%-15s %s %s ", "", question, hint)
		line, err := s.in.ReadString('\n')
		if err != nil {
			fmt.Fprintln(s.out)
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return yes
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}

// waitFor calls ok until it is true or d has passed.
func (s *setup) waitFor(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(s.poll) {
		if ok() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// answers is whether a loupe server is listening. /api/auth is the probe that
// answers a caller with no credential; /api/version wants one.
func (s *setup) answers() error {
	status, raw, err := s.c.exchange(context.Background(), http.MethodGet, "/api/auth", nil)
	if err != nil {
		return err
	}
	var a httpapi.AuthResponse
	if status != http.StatusOK || json.Unmarshal(raw, &a) != nil || a.Method == "" {
		return fmt.Errorf("%s answers, but not as a loupe this command knows (GET /api/auth: %d); update loupe, or stop what else uses the port", s.c.base, status)
	}
	return nil
}

func (s *setup) service() bool {
	err := s.answers()
	if err != nil {
		if !errors.Is(err, syscall.ECONNREFUSED) {
			s.row("✗", "Service", "%v", err)
			return false
		}
		s.row("✗", "Service", "nothing is running on %s", s.c.base.Host)
		if _, installed := s.brewService(); !installed || s.c.base.Port() != s.port {
			s.note("Start it with `loupe -addr %s`, then run `loupe setup` again.", s.c.base.Host)
			return false
		}
		if !s.offer("Start it now?", true, []string{"brew", "services", "start", "loupe"}) {
			return false
		}
		if !s.waitFor(s.startWait, func() bool { return s.answers() == nil }) {
			s.row("✗", "Service", "started, but it is not answering; see $(brew --prefix)/var/log/loupe.log")
			return false
		}
	}
	// With -no-auth there may be no token, and none is needed. Any other
	// server answers 401 without one.
	tok, tokErr := s.token()
	s.c.token = tok
	status, _, err := s.c.exchange(context.Background(), http.MethodGet, "/api/targets", nil)
	switch {
	case err != nil:
		s.row("✗", "Service", "%v", err)
		return false
	case status == http.StatusUnauthorized && tokErr != nil:
		s.row("✗", "Service", "running, but there is %v", tokErr)
		return false
	case status == http.StatusUnauthorized:
		s.row("✗", "Service", "running, but it refused the token; pass the one it was started with as -token")
		return false
	}
	s.row("✓", "Service", "running on %s", s.c.base)
	return true
}

// brewService reports whether Homebrew's loupe formula is installed, and
// whether its service is running.
func (s *setup) brewService() (running, installed bool) {
	if _, err := s.look("brew"); err != nil {
		return false, false
	}
	raw, err := s.output("brew", "services", "list", "--json")
	if err != nil {
		return false, false
	}
	var list []struct{ Name, Status string }
	if json.Unmarshal(raw, &list) != nil {
		return false, false
	}
	for _, f := range list {
		if f.Name == "loupe" {
			return f.Status == "started", true
		}
	}
	return false, false
}

func (s *setup) android() bool {
	const name = "Android"
	var st httpapi.AndroidCLIResponse
	if err := s.c.do(http.MethodGet, "/api/android/cli", nil, &st); err != nil {
		s.row("✗", name, "%v", err)
		return false
	}
	if st.ADBInstalled {
		if st.Installed {
			s.row("✓", name, "adb and the android CLI found")
		} else {
			s.row("✓", name, "adb found")
		}
		return true
	}
	if !st.Installing {
		s.row("✗", name, "adb is not installed")
		if !st.Installed && !st.CanInstall {
			s.note("Install the Android SDK platform-tools.")
			return false
		}
		if !s.ask {
			s.note("Fix:  run `loupe setup` in a terminal; loupe can install it")
			return false
		}
		what := "adb"
		if !st.Installed {
			what = "Google's android CLI and adb"
		}
		s.note("loupe can download and install %s.", what)
		if !s.confirm("Install it now?", false) {
			return false
		}
		if err := s.c.do(http.MethodPost, "/api/android/cli", nil, &st); err != nil {
			s.row("✗", name, "%v", err)
			return false
		}
	} else if !s.ask {
		s.row("✗", name, "adb is being installed")
		return false
	}
	step := ""
	var err error
	done := s.waitFor(s.installWait, func() bool {
		// Afresh each time: a field the server leaves out keeps its old value.
		st = httpapi.AndroidCLIResponse{}
		if err = s.c.do(http.MethodGet, "/api/android/cli", nil, &st); err != nil {
			return true
		}
		if st.Installing && st.Step != step {
			step = st.Step
			s.note("installing %s…", step)
		}
		return !st.Installing
	})
	switch {
	case err != nil:
		s.row("✗", name, "%v", err)
	case !done:
		s.row("✗", name, "still installing; run `loupe setup` again later")
	case st.Error != "":
		s.row("✗", name, "%s", st.Error)
	case !st.ADBInstalled:
		s.row("✗", name, "the install finished, but loupe still finds no adb")
	default:
		s.row("✓", name, "adb and the android CLI installed")
		return true
	}
	return false
}

// iosWorks is whether the server runs simcap: it offers iOS only then.
func (s *setup) iosWorks() (bool, error) {
	status, raw, err := s.c.exchange(context.Background(), http.MethodGet, "/api/devices/options", nil)
	if err != nil {
		return false, err
	}
	// 404 is a server that can create no device at all, so has no simcap.
	if status == http.StatusNotFound {
		return false, nil
	}
	var o httpapi.DeviceOptionsResponse
	if status != http.StatusOK {
		return false, fmt.Errorf("GET /api/devices/options: %d: %s", status, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return false, err
	}
	for _, p := range o.Platforms {
		if p.ID == "ios" {
			return true, nil
		}
	}
	return false, nil
}

func (s *setup) ios() bool {
	const name = "iOS"
	if s.goos != "darwin" {
		s.row("·", name, "needs a Mac")
		return false
	}
	works, err := s.iosWorks()
	if err != nil {
		s.row("✗", name, "%v", err)
		return false
	}
	if works {
		s.row("✓", name, "simcap found")
		return true
	}

	running, _ := s.brewService()
	restart := []string{"brew", "services", "restart", "loupe"}
	var cmds [][]string
	question := "Install it now?"
	if _, err := s.look("simcap"); err == nil {
		s.row("✗", name, "simcap is installed, but this loupe has not picked it up")
		if !running {
			s.note("Restart loupe.")
			return false
		}
		question = "Restart loupe now?"
	} else {
		s.row("✗", name, "simcap is not installed")
		// Command Line Tools alone have an xcodebuild that fails.
		if _, err := s.output("xcodebuild", "-version"); err != nil {
			s.note("It is built with Xcode, which was not found. Install Xcode, open it once,")
			s.note("then run `loupe setup` again.")
			return false
		}
		if _, err := s.look("brew"); err != nil {
			s.note("Install Homebrew, or run `make simcap` in a loupe checkout.")
			return false
		}
		cmds = append(cmds, []string{"brew", "install", "--HEAD", "bmcreations/tap/simcap"})
	}
	if running {
		cmds = append(cmds, restart)
		if s.ask {
			s.note("Restarting loupe ends any open stream.")
		}
	}
	if !s.offer(question, false, cmds...) {
		return false
	}
	if !running {
		s.note("Restart loupe to use it.")
		return false
	}
	// The server offers iOS once it has run simcap, a moment after it answers.
	if !s.waitFor(s.startWait, func() bool { ok, err := s.iosWorks(); return ok && err == nil }) {
		s.row("✗", name, "loupe restarted, but it still does not offer iOS; see $(brew --prefix)/var/log/loupe.log")
		return false
	}
	s.row("✓", name, "simcap found")
	return true
}

// claudePlugin is the loupe plugin's id in `claude plugin list`.
const claudePlugin = "loupe@loupe"

// claudePluginState reads `claude plugin list --json`. A project's own install
// is listed everywhere, so it counts only where projectEnabled says it does.
func claudePluginState(raw []byte) (installed, enabled bool, err error) {
	var list []struct {
		ID             string `json:"id"`
		Scope          string `json:"scope"`
		Enabled        bool   `json:"enabled"`
		ProjectEnabled bool   `json:"projectEnabled"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return false, false, err
	}
	for _, p := range list {
		if p.ID != claudePlugin {
			continue
		}
		if p.ProjectEnabled {
			return true, true, nil
		}
		if p.Scope != "project" && p.Scope != "local" {
			installed, enabled = true, enabled || p.Enabled
		}
	}
	return installed, enabled, nil
}

func quoteSetupArg(arg string) string {
	if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-./_@") == "" {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

// Only skip an offer for an entry we can confirm. A custom profile or
// JSON with comments may still get the default-no prompt.
func (s *setup) codeRegistered() bool {
	if s.codeConfig == "" {
		return false
	}
	raw, err := os.ReadFile(s.codeConfig)
	var config struct{ Servers map[string]json.RawMessage }
	return err == nil && json.Unmarshal(raw, &config) == nil && config.Servers["loupe"] != nil
}

func (s *setup) hosts() {
	fmt.Fprintln(s.out, "\nHosts")
	s.claude()
	command, _ := json.Marshal(s.loupe)
	found := func(cli, app string) bool {
		if cli != "" {
			if _, err := s.look(cli); err == nil {
				return true
			}
		}
		return s.installed != nil && s.installed(app)
	}
	if _, err := s.look("codex"); err == nil {
		if _, err := s.output("codex", "mcp", "get", "loupe"); err == nil {
			s.row("✓", "Codex", "loupe is registered")
		} else {
			s.row("·", "Codex", "register loupe")
			s.offer("Connect Codex?", false, []string{"codex", "mcp", "add", "loupe", "--", s.loupe, "mcp"})
		}
	} else if found("", "Codex") {
		s.row("·", "Codex", "~/.codex/config.toml")
		s.note("[mcp_servers.loupe]")
		s.note("command = %s", command)
		s.note(`args = ["mcp"]`)
	}
	if _, err := s.look("code"); err == nil {
		if s.codeRegistered() {
			s.row("✓", "VS Code", "loupe is registered")
		} else {
			s.row("·", "VS Code", "register loupe")
			s.offer("Connect VS Code?", false, []string{"code", "--add-mcp", fmt.Sprintf(`{"name":"loupe","command":%s,"args":["mcp"]}`, command)})
		}
	} else if found("", "Visual Studio Code") {
		s.row("·", "VS Code", `MCP: Open User Configuration (mcp.json)  {"servers":{"loupe":{"type":"stdio","command":%s,"args":["mcp"]}}}`, command)
	}
	if found("t3", "T3 Code") || found("", "T3 Code (Beta)") {
		s.row("·", "T3 Code", "use the loupe Claude Code plugin or run `codex mcp add loupe -- %s mcp` for Codex", quoteSetupArg(s.loupe))
	}
	for _, h := range []struct{ name, cli, app, config string }{
		{"Claude Desktop", "", "Claude", "Settings > Developer > Edit Config (claude_desktop_config.json)"},
		{"Cursor", "cursor", "Cursor", "~/.cursor/mcp.json"},
		{"Windsurf", "windsurf", "Windsurf", "Cascade > Open MCP config file (mcp_config.json)"},
		{"Antigravity", "antigravity", "Antigravity", "~/.gemini/config/mcp_config.json"},
	} {
		if found(h.cli, h.app) {
			s.row("·", h.name, "%s", h.config)
			s.note(`{"mcpServers":{"loupe":{"command":%s,"args":["mcp"]}}}`, command)
		}
	}
	s.row("·", "Other agents", "register `loupe mcp` as an MCP server")
}

func (s *setup) claude() {
	const name = "Claude Code"
	if _, err := s.look("claude"); err != nil {
		s.row("·", name, "not found")
		return
	}
	raw, err := s.output("claude", "plugin", "list", "--json")
	var installed, enabled bool
	if err == nil {
		installed, enabled, err = claudePluginState(raw)
	}
	if err != nil {
		s.row("✗", name, "`claude plugin list --json` failed (%v); update Claude Code, then run `loupe setup` again", err)
		return
	}
	if enabled {
		s.row("✓", name, "connected through the loupe plugin")
		return
	}
	// An entry from `claude mcp add` is connected too. Adding the plugin
	// beside it would list every tool twice. `get` exits 1 for no entry.
	if _, err := s.output("claude", "mcp", "get", "loupe"); err == nil {
		s.row("✓", name, "connected through `claude mcp add`")
		return
	}
	cmds := [][]string{{"claude", "plugin", "marketplace", "add", "bmcreations/loupe"}, {"claude", "plugin", "install", claudePlugin}}
	question, yes := "Connect it now?", true
	if installed {
		// Someone may have turned it off on purpose.
		question, yes = "Enable it now?", false
		s.row("✗", name, "the loupe plugin is installed, but disabled")
		cmds = [][]string{{"claude", "plugin", "enable", claudePlugin}}
	} else {
		s.row("✗", name, "installed, not connected to loupe")
	}
	if s.offer(question, yes, cmds...) {
		s.row("✓", name, "connected. Start a new session to use it.")
	}
}

// newSetupClient follows no redirect: loupe's API sends none, and Go keeps the
// Authorization header on one to another port of the same host.
func newSetupClient(addr string) (*adminClient, error) {
	c, err := newTokenlessClient(addr)
	if err != nil {
		return nil, err
	}
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c, nil
}

// signInURL is a page that opens loupe signed in: /pair with a one-use code,
// so the master token stays out of the URL and off the opener's command line.
// The session may mint codes, as the master token it stands in for can.
//
// Only a server that cannot take a code gets the token in the URL. Any other
// failure is an error, so a passing fault never puts the token there.
func (s *setup) signInURL() (string, error) {
	if s.c.token == "" {
		page := *s.c.base
		page.Path = "/"
		return page.String(), nil
	}
	ok, err := s.takesCode()
	if err != nil {
		return "", err
	}
	if !ok {
		page := *s.c.base
		page.Path, page.RawQuery = "/", url.Values{"token": {s.c.token}}.Encode()
		return page.String(), nil
	}
	var code httpapi.PairingResponse
	if err := s.c.do(http.MethodPost, "/api/pairings", httpapi.PairingRequest{Label: "loupe setup", CanPair: true}, &code); err != nil {
		return "", err
	}
	if code.Code == "" {
		return "", errors.New("the server sent no code")
	}
	page := *s.c.base
	page.Path, page.Fragment = httpapi.PairPagePath, "code="+code.Code
	return page.String(), nil
}

// takesCode is whether the server has /pair and a session store that loaded.
// It asks without the token: an older server answers 401 to /pair then, and
// could answer 404 or its own page to the token.
func (s *setup) takesCode() (bool, error) {
	tok := s.c.token
	s.c.token = ""
	defer func() { s.c.token = tok }()
	// Every server with this route sends pairing, so an answer without it is
	// a fault, not a no.
	var auth struct {
		Pairing *bool `json:"pairing"`
	}
	if err := s.c.do(http.MethodGet, "/api/auth", nil, &auth); err != nil {
		return false, err
	}
	if auth.Pairing == nil {
		return false, errors.New("the server did not say whether it takes codes")
	}
	if !*auth.Pairing {
		return false, nil
	}
	status, _, err := s.c.exchange(context.Background(), http.MethodGet, httpapi.PairPagePath, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusOK:
		return true, nil
	case status == http.StatusUnauthorized, status == http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("GET %s: %d", httpapi.PairPagePath, status)
}

// browser opens loupe signed in.
func (s *setup) browser() {
	opener := "xdg-open"
	if s.goos == "darwin" {
		opener = "open"
	}
	page, err := s.signInURL()
	if err != nil {
		fmt.Fprintf(s.out, "Could not sign your browser in: %v. Run `loupe setup` again.\n", err)
		return
	}
	fmt.Fprintln(s.out, "Opening loupe in your browser.")
	if _, err := s.output(opener, page); err != nil {
		// Never print the URL: it signs in whoever opens it.
		fmt.Fprintf(s.out, "Could not open it. Open %s yourself; it asks for the token.\n", s.c.base)
	}
}

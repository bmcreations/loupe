package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// toolsEnv is a Mac with no CLI and no adb. The installer downloads
// fakeCLIBin into its private path; the fake CLI's `sdk install
// platform-tools` writes adb to adbPath, unless sdkInstall says otherwise.
// Nothing here execs a real CLI or brew.
type toolsEnv struct {
	s      *Server
	rd     *RemoteDevices
	tools  *AndroidTools
	in     *CLIInstaller
	adb    string
	casks  *[]string
	kicks  atomic.Int32
	mu     sync.Mutex
	calls  [][]string
	result func(args []string) (stdout string)
	// exit, when set, is the error the fake CLI returns for args.
	exit func(args []string) error
	// hold, when set, makes `android update` wait for it to close.
	hold chan struct{}
	// help is what `android --help` prints with ANDROID_CLI_APKSIM=1, and
	// helpCalls the environment and arguments each ask carried.
	help      string
	helpCalls [][]string
	// packs is the engine packs directory the tools look in.
	packs string
}

func newToolsEnv(t *testing.T) *toolsEnv {
	t.Helper()
	in, asked := testInstaller(t, caskFor(t, fakeCLIBin), fakeCLIBin)
	e := &toolsEnv{in: in, adb: filepath.Join(t.TempDir(), "adb"), casks: asked, packs: t.TempDir(), help: helpWithoutAPKSim}
	e.tools = NewAndroidTools(AndroidToolsConfig{
		Installer:    in,
		FindCLI:      func() string { return fileOrEmpty(in.PrivatePath) },
		SDK:          func() string { return "/sdk" },
		FindADB:      func() string { return fileOrEmpty(e.adb) },
		ADBInstalled: func() { e.kicks.Add(1) },
		PacksDir:     func() string { return e.packs },
	})
	e.tools.runEnv = func(_ context.Context, cli string, env []string, args ...string) ([]byte, []byte, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.helpCalls = append(e.helpCalls, append(append([]string{cli}, env...), args...))
		return []byte(e.help), nil, nil
	}
	e.tools.run = func(_ context.Context, cli string, args ...string) ([]byte, []byte, error) {
		e.mu.Lock()
		e.calls = append(e.calls, append([]string{cli}, args...))
		result, exit, hold := e.result, e.exit, e.hold
		e.mu.Unlock()
		if hold != nil && slices.Contains(args, "update") && !slices.Contains(args, "sdk") {
			<-hold
		}
		var exitErr error
		if exit != nil {
			exitErr = exit(args)
		}
		if result != nil {
			return []byte(result(args)), nil, exitErr
		}
		// Only an install puts adb down; version probes and upgrades run
		// through here too.
		if slices.Contains(args, "install") {
			_ = os.WriteFile(e.adb, []byte("adb"), 0o755)
		}
		return nil, nil, nil
	}
	e.rd = NewRemoteDevices(e.tools.findCLI, func(string, string) {}, nil)
	e.rd.SetAndroidTools(e.tools)
	e.s = &Server{mgr: NewManager(target.Options{})}
	e.s.SetAndroidTools(e.tools)
	e.s.SetRemoteDevices(e.rd)
	return e
}

// work is what the fake CLI was asked to do, leaving out the version
// probes that GET /api/android/cli makes.
func (e *toolsEnv) work() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out [][]string
	for _, c := range e.calls {
		if a := c[1:]; !slices.Equal(a, []string{"--version"}) && !slices.Equal(a, []string{"version"}) {
			out = append(out, c)
		}
	}
	return out
}

// installs counts CLI installs: each looks up the cask record once.
func (e *toolsEnv) installs() int {
	n := 0
	for _, u := range *e.casks {
		if u == cliCaskURL {
			n++
		}
	}
	return n
}

func fileOrEmpty(p string) string {
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

// holdFetch makes the installer wait for release before each fetch.
func (e *toolsEnv) holdFetch() (release func()) {
	ch := make(chan struct{})
	fetch := e.in.fetch
	e.in.fetch = func(ctx context.Context, url string) ([]byte, error) {
		<-ch
		return fetch(ctx, url)
	}
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func androidStatus(t *testing.T, s *Server) AndroidCLIResponse {
	t.Helper()
	rec := do(s, http.MethodGet, "/api/android/cli", "")
	var st AndroidCLIResponse
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func remoteAccount(t *testing.T, s *Server) RemoteAccountResponse {
	t.Helper()
	var acct RemoteAccountResponse
	if err := json.Unmarshal(do(s, http.MethodGet, "/api/remote/account", "").Body.Bytes(), &acct); err != nil {
		t.Fatal(err)
	}
	return acct
}

func TestAndroidCLIRouteInstallsTheCLIThenADB(t *testing.T) {
	e := newToolsEnv(t)
	if st := androidStatus(t, e.s); st.Installed || st.ADBInstalled || !st.CanInstall || st.Installing {
		t.Fatalf("before = %+v", st)
	}
	release := e.holdFetch()
	rec := do(e.s, http.MethodPost, "/api/android/cli", "")
	var st AndroidCLIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); rec.Code != http.StatusAccepted || err != nil || !st.Installing || st.Step != stepCLI {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	release()
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	st = androidStatus(t, e.s)
	if !st.Installed || st.Path != e.in.PrivatePath || !st.ADBInstalled || st.ADBPath != e.adb || st.Error != "" {
		t.Fatalf("after = %+v", st)
	}
	want := []string{e.in.PrivatePath, "--sdk=/sdk", "sdk", "install", "platform-tools"}
	if len(e.work()) != 1 || strings.Join(e.work()[0], " ") != strings.Join(want, " ") {
		t.Errorf("CLI calls = %q, want one %q", e.work(), want)
	}
	// The device watcher is told adb is there, so it need not wait out
	// its backoff.
	if n := e.kicks.Load(); n != 1 {
		t.Errorf("ADBInstalled ran %d times, want 1", n)
	}
	// Nothing missing: 200, and nothing runs.
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusOK {
		t.Errorf("POST with both installed = %d %s", rec.Code, rec.Body)
	}
	if len(e.work()) != 1 || e.installs() != 1 {
		t.Errorf("second POST ran something: calls %q, installs %d", e.work(), e.installs())
	}
}

func TestAndroidCLIRouteInstallsOnlyADBWhenTheCLIIsThere(t *testing.T) {
	e := newToolsEnv(t)
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	e.in.fetch = func(context.Context, string) ([]byte, error) {
		t.Error("the CLI was installed again")
		return nil, nil
	}
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); !st.ADBInstalled || st.Error != "" {
		t.Errorf("after = %+v", st)
	}
}

func TestAndroidCLIRouteIs409WhileAnyInstallRuns(t *testing.T) {
	e := newToolsEnv(t)
	release := e.holdFetch()
	defer release()
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("first POST = %d %s", rec.Code, rec.Body)
	}
	rec := do(e.s, http.MethodPost, "/api/android/cli", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"installing"`) {
		t.Errorf("second POST = %d %s", rec.Code, rec.Body)
	}
	// The remote flow sees the same install and does not start another.
	if rec := do(e.s, http.MethodPost, "/api/remote/cli", ""); rec.Code != http.StatusAccepted {
		t.Errorf("remote POST = %d %s", rec.Code, rec.Body)
	}
	if acct := remoteAccount(t, e.s); !acct.CLIInstalling || acct.CLIInstalled {
		t.Errorf("remote account mid-install = %+v", acct)
	}
	release()
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if n := e.installs(); n != 1 {
		t.Errorf("%d CLI installs, want 1", n)
	}
	if acct := remoteAccount(t, e.s); !acct.CLIInstalled || acct.CLIInstalling || acct.CLIInstallError != "" {
		t.Errorf("remote account after = %+v", acct)
	}
}

func TestAndroidCLIRouteIs409WhileTheRemoteFlowInstalls(t *testing.T) {
	e := newToolsEnv(t)
	release := e.holdFetch()
	defer release()
	if rec := do(e.s, http.MethodPost, "/api/remote/cli", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("remote POST = %d %s", rec.Code, rec.Body)
	}
	if st := androidStatus(t, e.s); !st.Installing || st.Step != stepCLI {
		t.Errorf("GET during the remote install = %+v", st)
	}
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusConflict {
		t.Errorf("POST during the remote install = %d %s", rec.Code, rec.Body)
	}
	release()
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	// The remote flow installs the CLI only; adb is left to this route.
	if st := androidStatus(t, e.s); !st.Installed || st.ADBInstalled || len(e.work()) != 0 {
		t.Errorf("after the remote install = %+v, CLI calls %q", st, e.work())
	}
}

func TestAndroidCLIRouteFailsOnAnErrorLineDespiteExitZero(t *testing.T) {
	e := newToolsEnv(t)
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	e.result = func([]string) string { return "Downloading\nError: Failed to fetch the repository\n" }
	do(e.s, http.MethodPost, "/api/android/cli", "")
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	st := androidStatus(t, e.s)
	if st.ADBInstalled || st.Error != "Failed to fetch the repository" {
		t.Errorf("after = %+v", st)
	}
	// A CLI failure at the adb step is not a CLI install failure.
	if acct := remoteAccount(t, e.s); acct.CLIInstallError != "" {
		t.Errorf("remote account = %+v", acct)
	}
	if n := e.kicks.Load(); n != 0 {
		t.Errorf("ADBInstalled ran %d times after a failed install", n)
	}
}

func TestAndroidCLIRouteSaysWhenADBLandsOffPATH(t *testing.T) {
	e := newToolsEnv(t)
	sdk := t.TempDir()
	e.tools.cfg.SDK = func() string { return sdk }
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	inSDK := filepath.Join(sdk, "platform-tools", "adb")
	e.result = func([]string) string {
		_ = os.MkdirAll(filepath.Dir(inSDK), 0o755)
		_ = os.WriteFile(inSDK, []byte("adb"), 0o755)
		return ""
	}
	do(e.s, http.MethodPost, "/api/android/cli", "")
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); st.ADBInstalled || !strings.Contains(st.Error, "-adb "+inSDK) {
		t.Errorf("after = %+v", st)
	}
}

func TestAndroidCLIRouteWithoutAnInstaller(t *testing.T) {
	if rec := do(&Server{mgr: NewManager(target.Options{})}, http.MethodGet, "/api/android/cli", ""); rec.Code != http.StatusNotFound {
		t.Errorf("no tools = %d", rec.Code)
	}
	e := newToolsEnv(t)
	e.tools.cfg.Installer = nil
	if st := androidStatus(t, e.s); st.CanInstall {
		t.Errorf("GET = %+v", st)
	}
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusNotImplemented {
		t.Errorf("CLI missing = %d %s", rec.Code, rec.Body)
	}
	if rec := do(e.s, http.MethodPost, "/api/remote/cli", ""); rec.Code != http.StatusNotImplemented {
		t.Errorf("remote CLI missing = %d %s", rec.Code, rec.Body)
	}
	// With the CLI there, adb needs no installer.
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	if rec := do(e.s, http.MethodPost, "/api/android/cli", ""); rec.Code != http.StatusAccepted {
		t.Errorf("adb missing = %d %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
}

// Real output, read from the CLI and adb on a Mac: `android --version`,
// `adb version`, and `android sdk list platform-tools`.
const (
	realADBVersion = "Android Debug Bridge version 1.0.41\nVersion 37.0.1-15733141\nInstalled as /opt/homebrew/bin/adb\nRunning on Darwin 27.0.0 (arm64)\n"
	realSDKList    = "Installed packages:\n  platform-tools         36.0.0   ->        37.0.3  Android SDK Platform-Tools\n"
)

// toolsWithVersions is a Mac with both tools, the fake CLI and adb answering
// their version commands like the real ones.
func toolsWithVersions(t *testing.T) *toolsEnv {
	t.Helper()
	e := newToolsEnv(t)
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	_ = os.WriteFile(e.adb, []byte("adb"), 0o755)
	e.result = func(args []string) string {
		switch {
		case slices.Equal(args, []string{"--version"}):
			return "1.1.16919734\n"
		case slices.Equal(args, []string{"version"}):
			return realADBVersion
		case slices.Contains(args, "list"):
			return realSDKList
		}
		return ""
	}
	return e
}

func (e *toolsEnv) callLines() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var lines []string
	for _, c := range e.calls {
		lines = append(lines, strings.Join(c[1:], " "))
	}
	return lines
}

func TestAndroidCLIRouteReportsVersions(t *testing.T) {
	e := toolsWithVersions(t)
	st := androidStatus(t, e.s)
	if st.Version != "1.1.16919734" || st.ADBVersion != "37.0.1" || !st.CanUpgrade || !st.CanInstall {
		t.Fatalf("GET = %+v", st)
	}
	// A poll does not run either binary again.
	androidStatus(t, e.s)
	androidStatus(t, e.s)
	if got := e.callLines(); len(got) != 2 {
		t.Errorf("3 GETs ran %q, want one --version and one version", got)
	}
	// A new build at the same path is asked again.
	e.mu.Lock()
	e.result = func(args []string) string {
		if slices.Equal(args, []string{"--version"}) {
			return "1.2.1\n"
		}
		return realADBVersion
	}
	e.mu.Unlock()
	if err := os.WriteFile(e.in.PrivatePath, append([]byte("newer "), fakeCLIBin...), 0o755); err != nil {
		t.Fatal(err)
	}
	if st := androidStatus(t, e.s); st.Version != "1.2.1" {
		t.Errorf("after the CLI changed = %+v", st)
	}
}

func TestAndroidCLIRouteLeavesOutVersionsItCannotRead(t *testing.T) {
	e := newToolsEnv(t)
	body := func() map[string]any {
		var m map[string]any
		if err := json.Unmarshal(do(e.s, http.MethodGet, "/api/android/cli", "").Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// Nothing installed.
	m := body()
	for _, k := range []string{"version", "adbVersion"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s present with nothing installed: %v", k, m)
		}
	}
	if m["canUpgrade"] != false {
		t.Errorf("canUpgrade = %v with no CLI", m["canUpgrade"])
	}
	// Both installed, but neither says a version.
	_ = os.MkdirAll(filepath.Dir(e.in.PrivatePath), 0o755)
	_ = os.WriteFile(e.in.PrivatePath, fakeCLIBin, 0o755)
	_ = os.WriteFile(e.adb, []byte("adb"), 0o755)
	e.result = func([]string) string { return "Error: something else\n" }
	m = body()
	for _, k := range []string{"version", "adbVersion"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s present from an unreadable answer: %v", k, m)
		}
	}
	if m["installed"] != true || m["adbInstalled"] != true || m["canUpgrade"] != true {
		t.Errorf("GET = %v", m)
	}
}

func TestAndroidCLIResponseStillDecodesInAnOldClient(t *testing.T) {
	e := toolsWithVersions(t)
	var old struct {
		Installed    bool   `json:"installed"`
		Path         string `json:"path"`
		CanInstall   bool   `json:"canInstall"`
		Installing   bool   `json:"installing"`
		Step         string `json:"step"`
		Error        string `json:"error"`
		ADBInstalled bool   `json:"adbInstalled"`
		ADBPath      string `json:"adbPath"`
	}
	dec := json.NewDecoder(strings.NewReader(do(e.s, http.MethodGet, "/api/android/cli", "").Body.String()))
	if err := dec.Decode(&old); err != nil || !old.Installed || !old.ADBInstalled || !old.CanInstall {
		t.Errorf("old shape = %+v, %v", old, err)
	}
}

func TestAndroidUpgradeUpdatesTheCLIThenPlatformTools(t *testing.T) {
	e := toolsWithVersions(t)
	var steps []string
	var smu sync.Mutex
	inner := e.result
	e.result = func(args []string) string {
		if slices.Contains(args, "update") {
			smu.Lock()
			steps = append(steps, androidStatusStep(e.tools))
			smu.Unlock()
		}
		return inner(args)
	}
	rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", "")
	var st AndroidCLIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); rec.Code != http.StatusAccepted || err != nil || !st.Installing || st.Step != stepCLI {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); st.Error != "" || !st.Installed || !st.ADBInstalled {
		t.Errorf("after = %+v", st)
	}
	want := []string{
		"update",
		"--sdk=/sdk sdk list platform-tools",
		"--sdk=/sdk sdk update --no-downgrade platform-tools",
	}
	var upgrade []string
	for _, l := range e.callLines() {
		if l != "--version" && l != "version" {
			upgrade = append(upgrade, l)
		}
	}
	if !slices.Equal(upgrade, want) {
		t.Errorf("upgrade ran %q, want %q", upgrade, want)
	}
	if e.installs() != 0 {
		t.Errorf("an upgrade installed the CLI %d times", e.installs())
	}
	// The step names say where the upgrade is.
	smu.Lock()
	defer smu.Unlock()
	if !slices.Equal(steps, []string{stepCLI, stepPlatformTools}) {
		t.Errorf("steps at each update = %q", steps)
	}
}

func androidStatusStep(t *AndroidTools) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.step
}

func TestAndroidUpgradeSkipsPlatformToolsTheSDKLacks(t *testing.T) {
	e := toolsWithVersions(t)
	inner := e.result
	e.result = func(args []string) string {
		if slices.Contains(args, "list") {
			// adb is Homebrew's: the SDK lists platform-tools as available only.
			return "Available packages:\n  platform-tools         37.0.3   Android SDK Platform-Tools\n"
		}
		return inner(args)
	}
	do(e.s, http.MethodPost, "/api/android/cli/upgrade", "")
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); st.Error != "" {
		t.Errorf("after = %+v", st)
	}
	for _, l := range e.callLines() {
		if strings.Contains(l, "sdk update") {
			t.Errorf("updated platform-tools the SDK does not have: %q", e.callLines())
		}
	}
}

func TestAndroidUpgradeStopsAtACLIFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		result func([]string) string
		exit   func([]string) error
		want   string
	}{
		"an error line despite exit 0": {
			result: func(a []string) string {
				if slices.Contains(a, "update") {
					return "Checking\nError: could not reach dl.google.com\n"
				}
				return ""
			},
			want: "could not reach dl.google.com",
		},
		"a non-zero exit": {
			exit: func(a []string) error {
				if slices.Equal(a, []string{"update"}) {
					return errors.New("exit status 1")
				}
				return nil
			},
			want: "android update: exit status 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := toolsWithVersions(t)
			if tc.result != nil {
				e.result = tc.result
			}
			e.exit = tc.exit
			do(e.s, http.MethodPost, "/api/android/cli/upgrade", "")
			waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
			st := androidStatus(t, e.s)
			if st.Error != tc.want || !st.Installed {
				t.Errorf("after = %+v, want error %q", st, tc.want)
			}
			if got := e.callLines(); slices.ContainsFunc(got, func(l string) bool { return strings.Contains(l, "sdk") }) {
				t.Errorf("platform-tools ran after the CLI failed: %q", got)
			}
			// The CLI is installed, so this is not an install error.
			if acct := remoteAccount(t, e.s); acct.CLIInstallError != "" {
				t.Errorf("remote account = %+v", acct)
			}
		})
	}
}

func TestAndroidUpgradeReportsAPlatformToolsFailure(t *testing.T) {
	e := toolsWithVersions(t)
	inner := e.result
	e.result = func(args []string) string {
		if slices.Contains(args, "update") && slices.Contains(args, "sdk") {
			return "Error: Failed to fetch the repository\n"
		}
		return inner(args)
	}
	do(e.s, http.MethodPost, "/api/android/cli/upgrade", "")
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); st.Error != "Failed to fetch the repository" {
		t.Errorf("after = %+v", st)
	}
}

func TestAndroidUpgradeIs409WhileAnythingRuns(t *testing.T) {
	e := toolsWithVersions(t)
	e.hold = make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(e.hold) }) }
	defer release()
	if rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body)
	}
	// While it runs the versions are not read: the binary is being replaced.
	if st := androidStatus(t, e.s); !st.Installing || st.Version != "" || st.ADBVersion != "" {
		t.Errorf("GET mid-upgrade = %+v", st)
	}
	// The remote flow's account does not call an upgrade an install.
	if acct := remoteAccount(t, e.s); acct.CLIInstalling || !acct.CLIInstalled {
		t.Errorf("remote account mid-upgrade = %+v", acct)
	}
	rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"code":"installing"`) {
		t.Errorf("second upgrade = %d %s", rec.Code, rec.Body)
	}
	// Nothing is missing, so the install route has nothing to start; it
	// answers 200 and shows the upgrade running.
	var st AndroidCLIResponse
	rec = do(e.s, http.MethodPost, "/api/android/cli", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &st); rec.Code != http.StatusOK || err != nil || !st.Installing {
		t.Errorf("POST /api/android/cli mid-upgrade = %d %s", rec.Code, rec.Body)
	}
	release()
	waitFor(t, func() bool { return !androidStatus(t, e.s).Installing })
	if st := androidStatus(t, e.s); st.Version != "1.1.16919734" {
		t.Errorf("after = %+v", st)
	}
}

func TestAndroidUpgradeRefusals(t *testing.T) {
	if rec := do(&Server{mgr: NewManager(target.Options{})}, http.MethodPost, "/api/android/cli/upgrade", ""); rec.Code != http.StatusNotFound {
		t.Errorf("no tools = %d", rec.Code)
	}
	e := newToolsEnv(t)
	if rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("CLI missing = %d %s", rec.Code, rec.Body)
	}
	if rec := do(e.s, http.MethodGet, "/api/android/cli/upgrade", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", rec.Code)
	}
	e = toolsWithVersions(t)
	e.tools.cfg.Installer = nil
	if st := androidStatus(t, e.s); st.CanUpgrade || st.CanInstall {
		t.Errorf("GET without an installer = %+v", st)
	}
	if rec := do(e.s, http.MethodPost, "/api/android/cli/upgrade", ""); rec.Code != http.StatusNotImplemented {
		t.Errorf("no installer = %d %s", rec.Code, rec.Body)
	}
	for _, l := range e.callLines() {
		if l == "update" {
			t.Errorf("a server that cannot upgrade ran %q", l)
		}
	}
}

func TestParseToolVersions(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		parse          func([]byte) string
	}{
		{"cli", "1.1.16919734\n", "1.1.16919734", parseCLIVersion},
		{"cli with a blank first line", "\n 1.2.0 \n", "1.2.0", parseCLIVersion},
		{"cli banner", "Android CLI\n", "", parseCLIVersion},
		{"cli error", "Error: nope\n", "", parseCLIVersion},
		{"cli empty", "", "", parseCLIVersion},
		{"adb", realADBVersion, "37.0.1", parseADBVersion},
		{"adb without a build", "Android Debug Bridge version 1.0.41\nVersion 35.0.2\n", "35.0.2", parseADBVersion},
		{"adb protocol line only", "Android Debug Bridge version 1.0.41\n", "", parseADBVersion},
		{"adb empty", "", "", parseADBVersion},
	} {
		if got := tc.parse([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSDKHasInstalled(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want bool
	}{
		"installed with a newer release": {realSDKList, true},
		"installed and current":          {"Installed packages:\n  platform-tools         37.0.3   Android SDK Platform-Tools\n", true},
		"installed, then available":      {"Installed packages:\n  emulator  36.1.0  Emulator\n\nAvailable packages:\n  platform-tools  37.0.3  Android SDK Platform-Tools\n", false},
		"available only":                 {"Available packages:\n  platform-tools         37.0.3   Android SDK Platform-Tools\n", false},
		"another package":                {"Installed packages:\n  platform-tools-extra  1.0  Extra\n", false},
		"empty":                          {"", false},
	} {
		if got := sdkHasInstalled([]byte(tc.in), "platform-tools"); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestAndroidCLIRouteDoesNotWaitOnAHungCLI(t *testing.T) {
	defer func(a, b time.Duration) { versionTimeout, versionRetry = a, b }(versionTimeout, versionRetry)
	versionTimeout, versionRetry = 50*time.Millisecond, time.Hour
	e := toolsWithVersions(t)
	var probes atomic.Int32
	e.tools.run = func(ctx context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if slices.Equal(args, []string{"--version"}) {
			probes.Add(1)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		return []byte(realADBVersion), nil, nil
	}
	start := time.Now()
	if st := androidStatus(t, e.s); st.Version != "" || st.ADBVersion != "37.0.1" || !st.Installed {
		t.Errorf("GET = %+v", st)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("GET took %s with a hung CLI", d)
	}
	// Left alone until the retry: no second probe on the next polls.
	androidStatus(t, e.s)
	androidStatus(t, e.s)
	if n := probes.Load(); n != 1 {
		t.Errorf("hung CLI probed %d times, want 1", n)
	}
}

func TestAndroidCLIRouteDoesNotQueueBehindARunningProbe(t *testing.T) {
	e := toolsWithVersions(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	e.tools.run = func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if slices.Equal(args, []string{"--version"}) {
			close(started)
			<-release
			return []byte("1.1.16919734\n"), nil, nil
		}
		return nil, nil, nil
	}
	get := func() AndroidCLIResponse {
		var st AndroidCLIResponse
		_ = json.Unmarshal(do(e.s, http.MethodGet, "/api/android/cli", "").Body.Bytes(), &st)
		return st
	}
	go get()
	<-started
	done := make(chan AndroidCLIResponse)
	go func() { done <- get() }()
	select {
	case st := <-done:
		if st.Version != "" || !st.Installed {
			t.Errorf("GET beside a running probe = %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GET queued behind a running probe")
	}
}

// Real `android --help` output from CLI 1.1.17205650: without
// ANDROID_CLI_APKSIM=1 the apksim line is not there.
const (
	helpWithoutAPKSim = "Usage: android [-Vhv] [--sdk=PARAM] [COMMAND]\n  -h, --help       Shows the help message for the specified command\nCommands:\n  analyze     Analyzes the file(s) (AAB, APK, JAR, AAR) at the given location(s)\n              and reports back all available details\n  auth        Authentication commands. Log in to and out of Google services for\n              Android CLI\n"
	helpWithAPKSim    = "Usage: android [-Vhv] [--sdk=PARAM] [COMMAND]\n  -h, --help       Shows the help message for the specified command\nCommands:\n  analyze     Analyzes the file(s) (AAB, APK, JAR, AAR) at the given location(s)\n              and reports back all available details\n  apksim      Runs a single Android app natively on Linux x86_64 or macOS arm64\n              with apksim (API 37)\n  auth        Authentication commands. Log in to and out of Google services for\n              Android CLI\n"
)

func (e *toolsEnv) helpAsks() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]string(nil), e.helpCalls...)
}

func TestAndroidCLIRouteReportsAPKSimSupportAndPack(t *testing.T) {
	e := toolsWithVersions(t)
	e.help = helpWithAPKSim
	st := androidStatus(t, e.s)
	if !st.APKSimSupported || st.APKSimPackInstalled {
		t.Fatalf("GET = %+v, want supported with no pack", st)
	}
	// The pack sits under the CLI's version, which is 1.1.16919734 here.
	if err := os.MkdirAll(filepath.Join(e.packs, "1.1.16919734", "apksim"), 0o755); err != nil {
		t.Fatal(err)
	}
	if st := androidStatus(t, e.s); !st.APKSimSupported || !st.APKSimPackInstalled {
		t.Fatalf("GET with the pack = %+v", st)
	}
	// A pack for another CLI version is not this one's.
	e.result = func(args []string) string {
		if slices.Equal(args, []string{"--version"}) {
			return "1.2.0\n"
		}
		return realADBVersion
	}
	if err := os.WriteFile(e.in.PrivatePath, append([]byte("newer "), fakeCLIBin...), 0o755); err != nil {
		t.Fatal(err)
	}
	st = androidStatus(t, e.s)
	if st.Version != "1.2.0" || st.APKSimPackInstalled {
		t.Errorf("GET after an upgrade = %+v, want no pack for 1.2.0", st)
	}
	if want := (AndroidCLIResponse{}).APKSimSupported; want {
		t.Fatal("zero value is not false")
	}
}

// The help is asked once per build, with the variable that unhides apksim, and
// again only when the file changes.
func TestAPKSimHelpIsAskedOncePerBuild(t *testing.T) {
	e := toolsWithVersions(t)
	e.help = helpWithAPKSim
	for range 3 {
		androidStatus(t, e.s)
	}
	asks := e.helpAsks()
	if len(asks) != 1 || !slices.Equal(asks[0][1:], []string{"ANDROID_CLI_APKSIM=1", "--help"}) {
		t.Fatalf("3 GETs asked for help %q, want one with ANDROID_CLI_APKSIM=1 --help", asks)
	}
	// An upgrade that drops the command is seen at the next GET.
	e.mu.Lock()
	e.help = helpWithoutAPKSim
	e.mu.Unlock()
	if err := os.WriteFile(e.in.PrivatePath, append([]byte("older "), fakeCLIBin...), 0o755); err != nil {
		t.Fatal(err)
	}
	if st := androidStatus(t, e.s); st.APKSimSupported {
		t.Errorf("after the build changed = %+v", st)
	}
	if n := len(e.helpAsks()); n != 2 {
		t.Errorf("asked for help %d times, want 2", n)
	}
}

// A CLI without the command answers "no" once and is not asked again, which is
// what keeps a poll from running the CLI.
func TestAPKSimAbsentIsAnswerNotAFailure(t *testing.T) {
	e := toolsWithVersions(t)
	for range 3 {
		if st := androidStatus(t, e.s); st.APKSimSupported {
			t.Fatalf("GET = %+v", st)
		}
	}
	if n := len(e.helpAsks()); n != 1 {
		t.Errorf("asked for help %d times, want 1", n)
	}
}

// A help that never came, such as a CLI's first-ever run, is not "no apksim":
// it is asked again after versionRetry, and answers true once it lists it.
func TestAPKSimUnansweredHelpIsRetried(t *testing.T) {
	e := toolsWithVersions(t)
	e.help = ""
	old := versionRetry
	t.Cleanup(func() { versionRetry = old })
	versionRetry = time.Hour // so the second GET is inside the window however slow the run

	if st := androidStatus(t, e.s); st.APKSimSupported {
		t.Fatalf("GET = %+v", st)
	}
	androidStatus(t, e.s) // inside the retry window
	if n := len(e.helpAsks()); n != 1 {
		t.Fatalf("asked %d times inside the retry window, want 1", n)
	}
	e.mu.Lock()
	e.help = helpWithAPKSim
	e.mu.Unlock()
	// A new build of the CLI is a new cache key, so it is asked at once, and
	// with no retry window left over from the first answer.
	versionRetry = 0
	if err := os.WriteFile(e.in.PrivatePath, append([]byte("again "), fakeCLIBin...), 0o755); err != nil {
		t.Fatal(err)
	}
	if st := androidStatus(t, e.s); !st.APKSimSupported {
		t.Errorf("GET after the retry = %+v", st)
	}
}

func TestAPKSimNotAskedWithoutTheCLI(t *testing.T) {
	e := newToolsEnv(t)
	st := androidStatus(t, e.s)
	if st.APKSimSupported || st.APKSimPackInstalled {
		t.Errorf("GET = %+v", st)
	}
	if n := len(e.helpAsks()); n != 0 {
		t.Errorf("asked for help %d times with no CLI", n)
	}
	// Both keys are always present, false rather than left out.
	m := map[string]any{}
	if err := json.Unmarshal(do(e.s, http.MethodGet, "/api/android/cli", "").Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"apksimSupported", "apksimPackInstalled"} {
		if v, ok := m[k]; !ok || v != false {
			t.Errorf("%s = %v, %v; want false", k, v, ok)
		}
	}
}

// Rows and the platform need the setting on and the command present.
func TestAPKSimOfferedNeedsTheSettingAndTheCommand(t *testing.T) {
	e := toolsWithVersions(t)
	e.help = helpWithAPKSim
	if e.tools.APKSimOffered() {
		t.Error("offered with the setting off")
	}
	e.tools.SetAPKSim(true)
	if !e.tools.APKSimOffered() {
		t.Error("not offered with the setting on and the command there")
	}
	e.tools.SetAPKSim(false)
	if e.tools.APKSimOffered() {
		t.Error("still offered after the setting went off")
	}
	// On, with no support: nothing is offered.
	e = toolsWithVersions(t)
	e.tools.SetAPKSim(true)
	if e.tools.APKSimOffered() {
		t.Error("offered with the setting on and no apksim command")
	}
	var none *AndroidTools
	if none.APKSimOffered() {
		t.Error("a nil AndroidTools offers apksim")
	}
}

func TestParseAPKSimHelp(t *testing.T) {
	for name, tc := range map[string]struct {
		out                 string
		supported, answered bool
	}{
		"listed":       {helpWithAPKSim, true, true},
		"absent":       {helpWithoutAPKSim, false, true},
		"no output":    {"", false, false},
		"first-run":    {"Setting up the Android CLI...\n", false, false},
		"not a column": {"Commands:\n  auth   Logs in\n              apksim is mentioned here\n              apksim\n", false, true},
		"before list":  {"  apksim   not under Commands:\n", false, false},
	} {
		supported, answered := parseAPKSimHelp([]byte(tc.out))
		if supported != tc.supported || answered != tc.answered {
			t.Errorf("%s: parse = %v, %v; want %v, %v", name, supported, answered, tc.supported, tc.answered)
		}
	}
}

// The pack path carries the CLI version, which is output from another
// program: one that names a path out of the packs directory finds nothing.
func TestAPKSimPackInstalledStaysInsideThePacksDirectory(t *testing.T) {
	root := t.TempDir()
	packs := filepath.Join(root, "packs")
	if err := os.MkdirAll(filepath.Join(packs, "1.0", "apksim"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A file where the directory should be is not a pack.
	if err := os.MkdirAll(filepath.Join(packs, "2.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packs, "2.0", "apksim"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Not under packs/, but reachable by "..": root/1.0/apksim.
	if err := os.MkdirAll(filepath.Join(root, "1.0", "apksim"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := NewAndroidTools(AndroidToolsConfig{PacksDir: func() string { return packs }})
	for ver, want := range map[string]bool{"1.0": true, "2.0": false, "": false, "..": false, ".": false, "../1.0": false, "1.0/../../1.0": false, "9.9": false} {
		if got := tools.apksimPackInstalled(ver); got != want {
			t.Errorf("apksimPackInstalled(%q) = %v, want %v", ver, got, want)
		}
	}
}

// runCLIEnv adds to the process's environment, and the variable reaches the
// CLI. It runs a real child, a shell script standing in for the CLI.
func TestRunCLIEnvPassesTheVariable(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "android")
	script := "#!/bin/sh\nprintf '%s|%s|%s' \"$ANDROID_CLI_APKSIM\" \"$LOUPE_TEST_KEPT\" \"$1\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOUPE_TEST_KEPT", "kept")
	out, _, err := runCLIEnv(context.Background(), bin, []string{apksimEnv}, "--help")
	if err != nil || string(out) != "1|kept|--help" {
		t.Fatalf("runCLIEnv = %q, %v", out, err)
	}
}

// A help that hangs holds up only the GET that started it. Another GET, and
// APKSimOffered, which row listing will call, answer false without waiting or
// queueing, and the answer is there once the help comes.
func TestAPKSimHungHelpDoesNotBlockOthers(t *testing.T) {
	e := toolsWithVersions(t)
	started, release := make(chan struct{}), make(chan struct{})
	e.tools.runEnv = func(ctx context.Context, cli string, env []string, args ...string) ([]byte, []byte, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return []byte(helpWithAPKSim), nil, nil
	}
	e.tools.SetAPKSim(true)
	first := make(chan AndroidCLIResponse, 1)
	go func() { first <- androidStatus(t, e.s) }()
	<-started

	done := make(chan struct{})
	go func() {
		defer close(done)
		if st := androidStatus(t, e.s); st.APKSimSupported {
			t.Errorf("GET behind a running probe = %+v", st)
		}
		if e.tools.APKSimOffered() {
			t.Error("offered while the help is still being read")
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a GET or APKSimOffered waited on the running help")
	}
	close(release)
	if st := <-first; !st.APKSimSupported {
		t.Errorf("the GET that ran the help = %+v", st)
	}
	if !e.tools.APKSimOffered() {
		t.Error("not offered once the help answered")
	}
}

// A caller that asked while the help was being read got "not supported" and
// would not ask again, so the probe calls Changed once it has an answer: the
// first row scan that lost the race to a GET then lists the rows.
func TestAPKSimPendingProbeCallsChangedWhenAnswered(t *testing.T) {
	e := toolsWithVersions(t)
	var changed atomic.Int32
	e.tools.cfg.Changed = func() { changed.Add(1) }
	started, release := make(chan struct{}), make(chan struct{})
	e.tools.runEnv = func(ctx context.Context, cli string, env []string, args ...string) ([]byte, []byte, error) {
		close(started)
		<-release
		return []byte(helpWithAPKSim), nil, nil
	}
	e.tools.SetAPKSim(true)
	probed := make(chan struct{})
	go func() { defer close(probed); _ = androidStatus(t, e.s) }()
	<-started
	if offered, known := e.tools.APKSimSupport(); offered || known {
		t.Errorf("APKSimSupport during the probe = %v, %v; want false, false", offered, known)
	}
	close(release)
	<-probed
	waitFor(t, func() bool { return changed.Load() == 1 })
	if offered, known := e.tools.APKSimSupport(); !offered || !known {
		t.Errorf("APKSimSupport after the answer = %v, %v; want true, true", offered, known)
	}
}

// Nobody asked while the probe ran, so the answer changes nothing anyone
// acted on and Changed is not called.
func TestAPKSimProbeWithoutWaitersDoesNotCallChanged(t *testing.T) {
	e := toolsWithVersions(t)
	e.help = helpWithAPKSim
	var changed atomic.Int32
	e.tools.cfg.Changed = func() { changed.Add(1) }
	e.tools.SetAPKSim(true)
	if !e.tools.APKSimOffered() {
		t.Fatal("not offered")
	}
	time.Sleep(20 * time.Millisecond)
	if n := changed.Load(); n != 0 {
		t.Errorf("Changed ran %d times", n)
	}
}

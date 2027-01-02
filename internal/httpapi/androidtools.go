package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target/android/apksim"
)

// ErrCodeInstalling is the 409 of POST /api/android/cli while an install
// runs, whichever route started it.
const ErrCodeInstalling = "installing"

// versionTimeout bounds `android --version` (about 0.5s) and `adb version`. A
// CLI's first-ever run sets itself up for about 12s, so a probe that long is
// dropped, and asked again after versionRetry.
var versionTimeout = 5 * time.Second

// versionRetry is how long a probe that gave no version is left alone, so a
// CLI that hangs costs one GET versionTimeout, not every poll.
var versionRetry = 30 * time.Second

// platformToolsTimeout bounds `android sdk install platform-tools`, about
// 37 MB.
const platformToolsTimeout = 10 * time.Minute

// The steps of an install, in order.
const (
	stepCLI           = "cli"
	stepPlatformTools = "platform-tools"
)

// AndroidToolsConfig says how AndroidTools finds what it installs. Every func
// runs per call, so something installed while loupe runs is seen at once.
type AndroidToolsConfig struct {
	// Installer installs the CLI. Nil means it cannot, and a missing CLI is
	// then a 501.
	Installer *CLIInstaller
	// FindCLI locates the android CLI; "" means not installed.
	FindCLI func() string
	// SDK is the SDK root passed as --sdk, the same one AVDCreator passes.
	// Nil or "" lets the CLI choose, which is ~/Library/Android/sdk.
	SDK func() string
	// FindADB is the adb loupe would run, or "" when there is none. It must
	// resolve adb the way target.ADB does, so "installed" here means adb
	// calls work.
	FindADB func() string
	// ADBInstalled, if set, runs once the platform-tools step leaves adb
	// where FindADB sees it. It must not block.
	ADBInstalled func()
	// PacksDir is where the CLI keeps its engine packs, one directory per CLI
	// version. Nil or "" means ~/.android/cli/packs.
	PacksDir func() string
	// Changed, if set, runs after every install or upgrade ends, once the
	// slot is free, so whatever depends on the CLI can look again. It also
	// runs when an apksim support answer a caller was told is not known yet
	// comes in. It must not block.
	Changed func()
	Trace   func(map[string]any)
}

// AndroidTools installs what loupe needs for Android on a Mac with neither
// Android Studio nor an SDK: Google's android CLI, then adb through
// `android sdk install platform-tools`. The CLI fetches the emulator and a
// system image itself when it creates an AVD, so those are not installed
// here. POST /api/android/cli and POST /api/remote/cli share one, so two
// installs never run at once.
type AndroidTools struct {
	cfg AndroidToolsConfig
	// run executes the CLI; tests replace it.
	run func(ctx context.Context, cli string, args ...string) (stdout, stderr []byte, err error)
	// runEnv is run with extra environment variables; tests replace it.
	runEnv func(ctx context.Context, cli string, env []string, args ...string) (stdout, stderr []byte, err error)

	// versions remembers each probed binary's version until the file changes,
	// so GET does not run the CLI and adb on every poll.
	vmu      sync.Mutex
	versions map[versionKey]*versionEntry
	// apksimHelp remembers, for each build, whether its help lists apksim.
	apksimHelp map[versionKey]*apksimEntry

	// apksim is the apksim setting, set by SetAPKSim.
	apksim atomic.Bool

	mu sync.Mutex
	// step is the step running, or "" when no install is. upgrading is true
	// when it is an upgrade's, which /api/remote/account does not call an
	// install.
	step      string
	upgrading bool
	// cliErr is why the last CLI install failed; err is why the last
	// install failed at either step.
	cliErr string
	err    string
}

// NewAndroidTools returns an installer owner for cfg.
func NewAndroidTools(cfg AndroidToolsConfig) *AndroidTools {
	return &AndroidTools{cfg: cfg, run: runCLI, runEnv: runCLIEnv}
}

// SetAndroidTools enables /api/android/cli. Nil leaves it answering 404.
// Pass the same one to RemoteDevices.SetAndroidTools.
func (s *Server) SetAndroidTools(t *AndroidTools) { s.android = t }

// AndroidCLIResponse is GET /api/android/cli, POST's 200 and 202, and the 202
// of POST /api/android/cli/upgrade.
type AndroidCLIResponse struct {
	// Installed is true when the android CLI is found, at Path.
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	// Version is what `android --version` prints, such as "1.1.16919734".
	// It is left out when the CLI is not installed, did not answer, or an
	// install or upgrade is running.
	Version string `json:"version,omitempty"`
	// CanInstall is true when POST can install the CLI. It can always
	// install adb once the CLI is there.
	CanInstall bool `json:"canInstall"`
	// CanUpgrade is true when POST /api/android/cli/upgrade can run: the CLI
	// is installed and this server may change the Android tools, which is
	// the same server that CanInstall is true for.
	CanUpgrade bool `json:"canUpgrade"`
	// Installing is true while an install or an upgrade runs, from these
	// routes or POST /api/remote/cli; Step is "cli" or "platform-tools" then.
	Installing bool   `json:"installing"`
	Step       string `json:"step,omitempty"`
	// Error is why the last install or upgrade failed.
	Error string `json:"error,omitempty"`
	// ADBInstalled is true when there is an adb for loupe to run, at
	// ADBPath: -adb, else adb on PATH.
	ADBInstalled bool   `json:"adbInstalled"`
	ADBPath      string `json:"adbPath,omitempty"`
	// ADBVersion is the platform-tools release of that adb, such as "37.0.1".
	// It is left out when there is no adb, it did not answer, or an install
	// or upgrade is running.
	ADBVersion string `json:"adbVersion,omitempty"`
	// APKSimSupported is true when the installed CLI has the apksim command.
	// It is asked of the build's help once, and again when the file changes,
	// so it turns true after an upgrade that brings the command.
	APKSimSupported bool `json:"apksimSupported"`
	// APKSimPackInstalled is true when the CLI's apksim engine pack is on disk
	// for the installed CLI's version. An upgrade changes the version, so it
	// can turn false again until the pack is fetched.
	APKSimPackInstalled bool `json:"apksimPackInstalled"`
}

func (t *AndroidTools) findCLI() string {
	if t.cfg.FindCLI == nil {
		return ""
	}
	return t.cfg.FindCLI()
}

func (t *AndroidTools) findADB() string {
	if t.cfg.FindADB == nil {
		return ""
	}
	return t.cfg.FindADB()
}

func (t *AndroidTools) canInstallCLI() bool { return t != nil && t.cfg.Installer != nil }

// cliState is what /api/remote/account reports: whether the CLI step runs,
// and why the last one failed.
func (t *AndroidTools) cliState() (installing bool, failure string) {
	if t == nil {
		return false, ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.step == stepCLI && !t.upgrading, t.cliErr
}

func (t *AndroidTools) status() AndroidCLIResponse {
	t.mu.Lock()
	resp := AndroidCLIResponse{CanInstall: t.cfg.Installer != nil, Installing: t.step != "", Step: t.step, Error: t.err}
	t.mu.Unlock()
	resp.Path = t.findCLI()
	resp.Installed = resp.Path != ""
	resp.CanUpgrade = resp.CanInstall && resp.Installed
	resp.ADBPath = t.findADB()
	resp.ADBInstalled = resp.ADBPath != ""
	// A binary being replaced is not asked for its version.
	if !resp.Installing {
		if resp.Installed {
			resp.Version = t.probeVersion(resp.Path, parseCLIVersion, "--version")
		}
		if resp.ADBInstalled {
			resp.ADBVersion = t.probeVersion(resp.ADBPath, parseADBVersion, "version")
		}
		if resp.Installed {
			resp.APKSimSupported = t.apksimSupported(resp.Path)
			resp.APKSimPackInstalled = t.apksimPackInstalled(resp.Version)
		}
	}
	return resp
}

// versionKey identifies one build of a binary: the same path with another
// size or modification time is asked again.
type versionKey struct {
	path string
	mod  time.Time
	size int64
}

// versionEntry is what one build answered. An empty v is a probe that gave
// nothing, left alone until retry; probing is true while one runs.
type versionEntry struct {
	v       string
	retry   time.Time
	probing bool
}

// probeVersion runs bin with args and returns what parse reads from its
// output, or "" when it cannot. An answer is kept for as long as the file is
// the same. A probe that failed is not run again for versionRetry, and one
// already running is not waited for, so a GET never queues behind a hung CLI.
func (t *AndroidTools) probeVersion(bin string, parse func(out []byte) string, args ...string) string {
	fi, err := os.Stat(bin)
	if err != nil {
		return ""
	}
	key := versionKey{bin, fi.ModTime(), fi.Size()}
	t.vmu.Lock()
	if t.versions == nil {
		t.versions = map[versionKey]*versionEntry{}
	}
	e := t.versions[key]
	if e != nil && (e.v != "" || e.probing || time.Now().Before(e.retry)) {
		v := e.v
		t.vmu.Unlock()
		return v
	}
	if e == nil {
		e = &versionEntry{}
		t.versions[key] = e
	}
	e.probing = true
	t.vmu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	out, _, _ := t.run(ctx, bin, args...)
	v := parse(out)

	t.vmu.Lock()
	e.v, e.probing, e.retry = v, false, time.Now().Add(versionRetry)
	t.vmu.Unlock()
	return v
}

// apksimEnv makes the CLI list its apksim command, which it hides without it.
const apksimEnv = "ANDROID_CLI_APKSIM=1"

// apksimEntry is what one build's help said. answered is false for a probe that
// gave no help, such as a CLI's first-ever run, left alone until retry;
// probing is true while one runs. asked is true once a caller was told the
// answer is not known yet, so the answer, when it comes, calls Changed;
// rechecking is true once a probe that gave no help has scheduled the one
// Changed that asks again after retry.
type apksimEntry struct {
	answered, supported bool
	retry               time.Time
	probing             bool
	asked, rechecking   bool
}

// apksimSupported reports whether the CLI at bin lists an apksim command in
// `android --help` with ANDROID_CLI_APKSIM=1. The help is read, not a version
// number, because the first CLI version with apksim is unknown. It is asked
// once per binary path, size and modification time, so it runs again only
// after an install or an upgrade. Like probeVersion, a probe that gave nothing
// waits versionRetry, and one already running is not waited for.
func (t *AndroidTools) apksimSupported(bin string) bool {
	supported, _ := t.apksimSupport(bin)
	return supported
}

// apksimSupport is apksimSupported, and whether the answer is known: false
// while a probe runs, or after one that gave no help until it is retried.
// A caller told "not known" hears from Changed once the answer is.
func (t *AndroidTools) apksimSupport(bin string) (supported, known bool) {
	fi, err := os.Stat(bin)
	if err != nil {
		return false, true
	}
	key := versionKey{bin, fi.ModTime(), fi.Size()}
	t.vmu.Lock()
	if t.apksimHelp == nil {
		t.apksimHelp = map[versionKey]*apksimEntry{}
	}
	e := t.apksimHelp[key]
	if e != nil && (e.answered || e.probing || time.Now().Before(e.retry)) {
		ok, known := e.answered && e.supported, e.answered
		if !known {
			e.asked = true
		}
		t.vmu.Unlock()
		return ok, known
	}
	if e == nil {
		e = &apksimEntry{}
		t.apksimHelp[key] = e
	}
	e.probing = true
	t.vmu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	out, stderr, _ := t.runEnv(ctx, bin, []string{apksimEnv}, "--help")
	supported, answered := parseAPKSimHelp(append(out, stderr...))

	t.vmu.Lock()
	e.answered, e.supported, e.probing, e.retry = answered, supported, false, time.Now().Add(versionRetry)
	// This caller is told "not known" too when the help said nothing.
	notify := answered && e.asked
	recheck := !answered && !e.rechecking
	if !answered {
		e.asked = true
		e.rechecking = true
	}
	t.vmu.Unlock()
	if changed := t.cfg.Changed; changed != nil {
		if notify {
			changed()
		}
		if recheck {
			time.AfterFunc(versionRetry, changed)
		}
	}
	return supported, answered
}

// SetAPKSim sets whether the apksim setting is on. It applies at once.
func (t *AndroidTools) SetAPKSim(on bool) { t.apksim.Store(on) }

// APKSimOffered is whether apksim rows are listed and the apksim platform is
// offered: the setting is on and the installed CLI has the apksim command. The
// manager and the device creator ask this; with the setting on and no support,
// they offer nothing, and Settings says why.
func (t *AndroidTools) APKSimOffered() bool {
	offered, _ := t.APKSimSupport()
	return offered
}

// APKSimSupport is APKSimOffered, and whether that answer is known. It is not
// known while an install runs, while the CLI's help is being read, or after a
// help that said nothing until it is read again; each of those calls Changed
// when it ends. Rows are unlisted only on a known "not offered".
func (t *AndroidTools) APKSimSupport() (offered, known bool) {
	if t == nil || !t.apksim.Load() {
		return false, true
	}
	t.mu.Lock()
	installing := t.step != ""
	t.mu.Unlock()
	if installing {
		return false, false
	}
	cli := t.findCLI()
	if cli == "" {
		return false, true
	}
	return t.apksimSupport(cli)
}

// apksimPackInstalled is whether <packs>/<cliVersion>/apksim exists. The pack
// path carries the CLI's version, so an unknown version has no pack to find.
func (t *AndroidTools) apksimPackInstalled(cliVersion string) bool {
	return apksim.PackDir(t.packsDir(), cliVersion) != ""
}

// packsDir is PacksDir, else ~/.android/cli/packs, or "" with no home.
func (t *AndroidTools) packsDir() string {
	if t.cfg.PacksDir != nil {
		if dir := t.cfg.PacksDir(); dir != "" {
			return dir
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".android", "cli", "packs")
}

// APKSimPackDir is the installed CLI's apksim engine pack, or "" when there
// is no CLI, it gave no version, or the pack is not on disk. The version is
// probed once per build, as for GET /api/android/cli.
func (t *AndroidTools) APKSimPackDir() string {
	if t == nil {
		return ""
	}
	cli := t.findCLI()
	if cli == "" {
		return ""
	}
	return apksim.PackDir(t.packsDir(), t.probeVersion(cli, parseCLIVersion, "--version"))
}

var apksimCommandRE = lazyregexp.New(`^ {1,4}apksim(\s|$)`)

// parseAPKSimHelp reads `android --help`. answered is true when the output is
// a help listing, which has a "Commands:" heading, so a timeout, a crash or a
// first-run banner is not taken for "the CLI has no apksim". supported is true
// when a command line under it names apksim.
func parseAPKSimHelp(out []byte) (supported, answered bool) {
	in := false
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.TrimSpace(line) == "Commands:":
			in, answered = true, true
		case in && apksimCommandRE.MatchString(line):
			return true, true
		}
	}
	return false, answered
}

// runCLIEnv is runCLI with extra environment variables added to the process's.
func runCLIEnv(ctx context.Context, cli string, env []string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, cli, args...)
	cmd.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

var (
	cliVersionRE = lazyregexp.New(`^[0-9]+(\.[0-9]+)+\S*$`)
	adbBuildRE   = lazyregexp.New(`^Version ([0-9]+(?:\.[0-9]+)+)(?:-\S+)?$`)
)

// parseCLIVersion reads `android --version`, which prints the version alone
// on one line: "1.1.16919734".
func parseCLIVersion(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			if cliVersionRE.MatchString(l) {
				return l
			}
			return ""
		}
	}
	return ""
}

// parseADBVersion reads `adb version`: the platform-tools release is on the
// "Version 37.0.1-15733141" line, without the build number. The first line,
// "Android Debug Bridge version 1.0.41", is the adb protocol's version, which
// stays put across releases, so it is no use for telling an old adb from a
// new one.
func parseADBVersion(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if m := adbBuildRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			return m[1]
		}
	}
	return ""
}

var errInstalling = errors.New("an install of the Android tools is already running")

// begin claims the one install slot.
func (t *AndroidTools) begin(step string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.step != "" {
		return errInstalling
	}
	t.step, t.cliErr, t.err = step, "", ""
	return nil
}

func (t *AndroidTools) setStep(step string) {
	t.mu.Lock()
	t.step = step
	t.mu.Unlock()
}

// finish frees the slot and keeps why the install failed, if it did.
func (t *AndroidTools) finish(step string, err error) {
	t.mu.Lock()
	t.step, t.upgrading = "", false
	if err != nil {
		t.err = err.Error()
		if step == stepCLI {
			t.cliErr = t.err
		}
	}
	t.mu.Unlock()
	if t.cfg.Changed != nil {
		t.cfg.Changed()
	}
}

func (t *AndroidTools) record(rec map[string]any) {
	if t.cfg.Trace != nil {
		rec["kind"] = "android"
		t.cfg.Trace(rec)
	}
}

// installCLI starts a CLI install and returns at once. It does nothing while
// another install runs: POST /api/remote/cli then reports that one.
func (t *AndroidTools) installCLI() {
	if t.cfg.Installer == nil || t.begin(stepCLI) != nil {
		return
	}
	go func() {
		err := t.cliStep()
		t.finish(stepCLI, err)
	}()
}

// installAll starts whichever of the CLI and adb are missing, or says why it
// cannot. started is false when nothing was missing.
func (t *AndroidTools) installAll() (started bool, err error) {
	needCLI, needADB := t.findCLI() == "", t.findADB() == ""
	if !needCLI && !needADB {
		return false, nil
	}
	first := stepPlatformTools
	if needCLI {
		if t.cfg.Installer == nil {
			return false, errCannotInstallCLI
		}
		first = stepCLI
	}
	if err := t.begin(first); err != nil {
		return false, err
	}
	go func() {
		step := first
		var err error
		if step == stepCLI {
			err = t.cliStep()
		}
		if err == nil && t.findADB() == "" {
			step = stepPlatformTools
			t.setStep(step)
			err = t.platformToolsStep()
			if err == nil && t.cfg.ADBInstalled != nil {
				t.cfg.ADBInstalled()
			}
		}
		t.finish(step, err)
	}()
	return true, nil
}

var errCannotInstallCLI = errors.New("this server cannot install the android CLI")

func (t *AndroidTools) cliStep() error {
	ctx, cancel := context.WithTimeout(context.Background(), cliInstallTimeout)
	defer cancel()
	how, err := t.cfg.Installer.Install(ctx)
	if err == nil && t.findCLI() == "" {
		err = fmt.Errorf("installed the android CLI by %s, but it is not where this server looks", how)
	}
	rec := map[string]any{"action": "install-cli", "how": how}
	if err != nil {
		rec["error"] = err.Error()
	}
	t.record(rec)
	return err
}

// platformToolsStep runs `android sdk install platform-tools`. The verdict is
// adb being there after it with no "Error:" line, never the exit status: the
// CLI exits 0 after printing one.
func (t *AndroidTools) platformToolsStep() error {
	start := time.Now()
	err := t.installPlatformTools()
	rec := map[string]any{"action": "install-platform-tools", "tookMs": time.Since(start).Milliseconds()}
	if err != nil {
		rec["error"] = err.Error()
	}
	t.record(rec)
	return err
}

func (t *AndroidTools) installPlatformTools() error {
	cli := t.findCLI()
	if cli == "" {
		return errNoCLI
	}
	ctx, cancel := context.WithTimeout(context.Background(), platformToolsTimeout)
	defer cancel()
	args := append(sdkArgs(t.cfg.SDK), "sdk", "install", "platform-tools")
	out, stderr, runErr := t.run(ctx, cli, args...)
	if failure := cliErrorLine(out, stderr); failure != "" {
		return errors.New(failure)
	}
	if t.findADB() != "" {
		return nil
	}
	// Installed into the SDK, but loupe runs adb from -adb or PATH, and
	// neither reaches it. Handset puts <sdk>/platform-tools on loupe's PATH
	// up front, so this is a loupe started some other way.
	if t.cfg.SDK != nil {
		if root := t.cfg.SDK(); root != "" {
			p := filepath.Join(root, "platform-tools", "adb")
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return fmt.Errorf("adb is installed at %s, but this server runs adb from its PATH, which does not reach it; restart loupe with -adb %s", p, p)
			}
		}
	}
	failure := strings.TrimSpace(string(stderr))
	if failure == "" && runErr != nil {
		failure = runErr.Error()
	}
	if failure == "" {
		failure = "the android CLI finished without installing adb"
	}
	return errors.New(failure)
}

var (
	errNotInstalled  = errors.New("the android CLI is not installed, so there is nothing to upgrade")
	errCannotUpgrade = errors.New("this server cannot upgrade the Android tools")
)

// upgradeAll starts upgrading the CLI, then the SDK's platform-tools, and
// returns at once. The CLI must already be installed: installing what is
// missing stays with installAll.
func (t *AndroidTools) upgradeAll() error {
	if t.cfg.Installer == nil {
		return errCannotUpgrade
	}
	if t.findCLI() == "" {
		return errNotInstalled
	}
	if err := t.begin(stepCLI); err != nil {
		return err
	}
	t.mu.Lock()
	t.upgrading = true
	t.mu.Unlock()
	go func() {
		err := t.cliUpgradeStep()
		if err == nil {
			t.setStep(stepPlatformTools)
			err = t.platformToolsUpgradeStep()
		}
		// Not stepCLI: finish would call a failed upgrade a failed install
		// in /api/remote/account, and the CLI is installed.
		t.finish("upgrade", err)
	}()
	return nil
}

// cliUpgradeStep runs `android update`, the CLI's own self-update. Its
// verdict is an "Error:" line or a non-zero exit, and then the CLI still being
// where this server looks. A CLI already current is not told apart from one
// that was just updated.
func (t *AndroidTools) cliUpgradeStep() error {
	start := time.Now()
	err := t.upgradeCLI()
	rec := map[string]any{"action": "upgrade-cli", "tookMs": time.Since(start).Milliseconds()}
	if err != nil {
		rec["error"] = err.Error()
	}
	t.record(rec)
	return err
}

func (t *AndroidTools) upgradeCLI() error {
	cli := t.findCLI()
	if cli == "" {
		return errNoCLI
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliInstallTimeout)
	defer cancel()
	out, stderr, runErr := t.run(ctx, cli, "update")
	if failure := cliErrorLine(out, stderr); failure != "" {
		return errors.New(failure)
	}
	if runErr != nil {
		failure := strings.TrimSpace(string(stderr))
		if failure == "" {
			failure = runErr.Error()
		}
		return fmt.Errorf("android update: %s", failure)
	}
	if t.findCLI() == "" {
		return errors.New("the android CLI is missing after its update")
	}
	return nil
}

func (t *AndroidTools) platformToolsUpgradeStep() error {
	start := time.Now()
	updated, err := t.upgradePlatformTools()
	rec := map[string]any{"action": "upgrade-platform-tools", "updated": updated, "tookMs": time.Since(start).Milliseconds()}
	if err != nil {
		rec["error"] = err.Error()
	}
	t.record(rec)
	return err
}

// upgradePlatformTools runs `android sdk update platform-tools` when the SDK
// has platform-tools. Without them there is nothing to update: the adb loupe
// runs comes from somewhere else, such as Homebrew's android-platform-tools,
// and installing platform-tools stays with POST /api/android/cli.
func (t *AndroidTools) upgradePlatformTools() (updated bool, err error) {
	cli := t.findCLI()
	if cli == "" {
		return false, errNoCLI
	}
	ctx, cancel := context.WithTimeout(context.Background(), platformToolsTimeout)
	defer cancel()
	out, stderr, runErr := t.run(ctx, cli, append(sdkArgs(t.cfg.SDK), "sdk", "list", "platform-tools")...)
	if failure := cliErrorLine(out, stderr); failure != "" {
		return false, errors.New(failure)
	}
	if runErr != nil && len(out) == 0 {
		return false, fmt.Errorf("android sdk list: %w", runErr)
	}
	if !sdkHasInstalled(out, "platform-tools") {
		return false, nil
	}
	out, stderr, runErr = t.run(ctx, cli, append(sdkArgs(t.cfg.SDK), "sdk", "update", "--no-downgrade", "platform-tools")...)
	if failure := cliErrorLine(out, stderr); failure != "" {
		return true, errors.New(failure)
	}
	if runErr != nil {
		failure := strings.TrimSpace(string(stderr))
		if failure == "" {
			failure = runErr.Error()
		}
		return true, fmt.Errorf("android sdk update platform-tools: %s", failure)
	}
	return true, nil
}

// sdkHasInstalled reports whether `android sdk list` names pkg under
// "Installed packages:". A row is "  platform-tools   36.0.0   ->   37.0.3
// Android SDK Platform-Tools", the arrow showing a newer release.
func sdkHasInstalled(out []byte, pkg string) bool {
	in := false
	for _, line := range strings.Split(string(out), "\n") {
		l := strings.TrimSpace(line)
		switch {
		case l == "":
		case strings.HasSuffix(l, ":"):
			in = strings.HasPrefix(l, "Installed packages")
		case in:
			if f := strings.Fields(l); len(f) > 0 && f[0] == pkg {
				return true
			}
		}
	}
	return false
}

// handleAndroidCLIUpgrade is POST /api/android/cli/upgrade.
func (s *Server) handleAndroidCLIUpgrade(w http.ResponseWriter, r *http.Request) {
	t := s.android
	if t == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "this server cannot upgrade the Android tools"})
		return
	}
	switch err := t.upgradeAll(); {
	case errors.Is(err, errInstalling):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error(), Code: ErrCodeInstalling})
	case errors.Is(err, errNotInstalled):
		// 503 is what every route that needs the CLI answers without it.
		writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: err.Error()})
	case errors.Is(err, errCannotUpgrade):
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: err.Error()})
	default:
		writeJSON(w, http.StatusAccepted, t.status())
	}
}

// handleAndroidCLI is GET and POST /api/android/cli. It sits beside
// /api/avds rather than under /api/remote: emulators need the CLI and adb
// with no Firebase account at all.
func (s *Server) handleAndroidCLI(w http.ResponseWriter, r *http.Request) {
	t := s.android
	if t == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "this server cannot install the Android tools"})
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, t.status())
		return
	}
	started, err := t.installAll()
	switch {
	case errors.Is(err, errInstalling):
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error(), Code: ErrCodeInstalling})
	case errors.Is(err, errCannotInstallCLI):
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{Error: err.Error()})
	case started:
		writeJSON(w, http.StatusAccepted, t.status())
	default:
		writeJSON(w, http.StatusOK, t.status())
	}
}

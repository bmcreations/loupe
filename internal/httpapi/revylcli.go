package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/target/revyl"
)

// revylInstallScript is Revyl's installer. It puts the latest release in
// $REVYL_INSTALL_DIR, checks it against the release's checksums, and with
// REVYL_NO_MODIFY_PATH=1 leaves the shell's rc files alone. Running it is
// also how an older CLI is upgraded: ~/.revyl/bin is the first place
// revyl.FindCLI looks, so the new binary wins over one elsewhere.
const (
	revylInstallScript = "https://revyl.com/install.sh"
	// revylScriptMaxBytes bounds the script, a few KB of sh.
	revylScriptMaxBytes = 1 << 20
)

// RevylInstaller installs or upgrades the revyl CLI into ~/.revyl/bin with
// Revyl's install script. It needs no admin rights and no Homebrew.
type RevylInstaller struct {
	// Home holds .revyl/bin. Tests set it to a temporary directory.
	Home string

	fetch   func(ctx context.Context, url string, max int64) ([]byte, error)
	run     func(ctx context.Context, script string, env []string) error
	version func(ctx context.Context, path string) (revyl.Version, error)
}

// NewRevylInstaller installs under the user's home directory.
func NewRevylInstaller() *RevylInstaller {
	home, _ := os.UserHomeDir()
	return &RevylInstaller{Home: home}
}

// Path is where the installed binary lands.
func (in *RevylInstaller) Path() string {
	if in.Home == "" {
		return ""
	}
	return filepath.Join(in.Home, ".revyl", "bin", "revyl")
}

// Install runs the install script, then checks the binary it left is at
// least revyl.MinCLIVersion.
func (in *RevylInstaller) Install(ctx context.Context) error {
	path := in.Path()
	if path == "" {
		return errors.New("no home directory to put the revyl CLI in")
	}
	fetch := in.fetch
	if fetch == nil {
		fetch = fetchLimited
	}
	script, err := fetch(ctx, revylInstallScript, revylScriptMaxBytes)
	if err != nil {
		return fmt.Errorf("download Revyl's install script: %w", err)
	}
	if !bytes.HasPrefix(script, []byte("#!")) {
		return errors.New("Revyl's install script is not a shell script")
	}
	dir, err := os.MkdirTemp("", "loupe-revyl-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "install.sh")
	if err := os.WriteFile(file, script, 0o600); err != nil {
		return err
	}
	run := in.run
	if run == nil {
		run = runScript
	}
	if err := run(ctx, file, in.env()); err != nil {
		return fmt.Errorf("Revyl's install script: %w", err)
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("Revyl's install script left no revyl at %s", path)
	}
	version := in.version
	if version == nil {
		version = func(ctx context.Context, p string) (revyl.Version, error) {
			return revyl.CLI{Path: p}.Version(ctx)
		}
	}
	v, err := version(ctx, path)
	if err != nil {
		return err
	}
	if v.Less(revyl.MinVersion()) {
		return fmt.Errorf("Revyl's install script installed revyl %s; loupe needs %s or newer", v, revyl.MinCLIVersion)
	}
	return nil
}

// env is the script's environment: HOME and the install directory, no
// rc-file edits, and the CLI's own telemetry and update check off.
func (in *RevylInstaller) env() []string {
	// Only what the script needs: PATH, locale, proxies and REVYL_*, so
	// other providers' credentials never reach it.
	return cloud.ChildEnv([]string{"REVYL_"},
		"HOME="+in.Home,
		"REVYL_INSTALL_DIR="+filepath.Dir(in.Path()),
		"REVYL_NO_MODIFY_PATH=1",
		"REVYL_TELEMETRY_DISABLED=1",
		"REVYL_NO_UPDATE_NOTIFIER=1",
		"NO_COLOR=1",
	)
}

// runScript runs an install script with sh, and returns its last line of
// output when it fails.
func runScript(ctx context.Context, script string, env []string) error {
	cmd := exec.CommandContext(ctx, "/bin/sh", script)
	cmd.Env = env
	cmd.Dir = filepath.Dir(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
			return fmt.Errorf("%w: %s", err, last)
		}
		return err
	}
	return nil
}

// fetchLimited reads url, refusing a body over max bytes.
func fetchLimited(ctx context.Context, url string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is larger than %d KB", url, max>>10)
	}
	return b, nil
}

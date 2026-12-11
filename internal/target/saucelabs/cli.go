package saucelabs

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TunnelProcess represents a running `access-api-connect` subprocess.
type TunnelProcess struct {
	// Output streams combined stdout/stderr lines from the tunnel CLI.
	Output io.ReadCloser
	// Wait blocks until the subprocess exits and returns its exit error.
	Wait func() error
	// Close terminates the subprocess and releases its resources.
	Close func() error
}

// TunnelStarter launches `access-api-connect` for a session.
// bin is the resolved binary path, args are argv (never containing secrets),
// and env contains the subprocess environment variables (including SAUCE_*).
type TunnelStarter func(ctx context.Context, bin string, args []string, env []string) (*TunnelProcess, error)

// FindCLI locates the `access-api-connect` binary: an explicit override path
// first, then common Homebrew and user bin directories (which launchd's PATH
// does not include), PATH, and loupe's private bin directory.
// Returns "" when not found.
func FindCLI(override string) string {
	cands := []string{strings.TrimSpace(override)}
	cands = append(cands,
		"/opt/homebrew/bin/"+CLIBinaryName,
		"/usr/local/bin/"+CLIBinaryName,
	)
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands,
			filepath.Join(home, "bin", CLIBinaryName),
			filepath.Join(home, ".local", "bin", CLIBinaryName),
		)
	}
	if p, err := exec.LookPath(CLIBinaryName); err == nil {
		cands = append(cands, p)
	}
	if cfgDir, err := os.UserConfigDir(); err == nil {
		cands = append(cands, filepath.Join(cfgDir, "loupe", "bin", CLIBinaryName))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

var (
	reHostPort = regexp.MustCompile(`(?i)\b(?:localhost|127\.0\.0\.1):(\d{1,5})\b`)
	reADBPort  = regexp.MustCompile(`(?i)\badb\b[^\n]*?\bport[:=\s]+(\d{1,5})\b`)
)

// ParseADBSerial extracts a local ADB serial ("localhost:<port>") from a line
// of `access-api-connect` output, or returns "" if none is present.
func ParseADBSerial(line string) string {
	for _, re := range []*regexp.Regexp{reHostPort, reADBPort} {
		if m := re.FindStringSubmatch(line); m != nil {
			port, err := strconv.Atoi(m[1])
			if err == nil && port >= 1 && port <= 65535 {
				return "localhost:" + strconv.Itoa(port)
			}
		}
	}
	return ""
}

// buildTunnelEnv returns a copy of base with any pre-existing SAUCE_USERNAME,
// SAUCE_ACCESS_KEY, and SAUCE_REGION variables replaced by the resolved values.
func buildTunnelEnv(base []string, username, accessKey, region string) []string {
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case EnvUsername, EnvAccessKey, EnvRegion:
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		EnvUsername+"="+username,
		EnvAccessKey+"="+accessKey,
		EnvRegion+"="+region,
	)
	return out
}

// defaultStartTunnel spawns `access-api-connect` as a long-lived subprocess
// whose lifetime is controlled by TunnelProcess.Close (not the Connect call's
// handshake context).
func defaultStartTunnel(_ context.Context, bin string, args []string, env []string) (*TunnelProcess, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}

	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		_ = pw.Close()
		close(done)
	}()

	waitFn := func() error {
		<-done
		return waitErr
	}

	var closeOnce sync.Once
	closeFn := func() error {
		closeOnce.Do(func() {
			_ = pr.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Signal(os.Interrupt)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-done
			}
		})
		return nil
	}

	return &TunnelProcess{
		Output: pr,
		Wait:   waitFn,
		Close:  closeFn,
	}, nil
}

type serialScanResult struct {
	serial   string
	lastLine string
	err      error
}

func waitForTunnelSerial(ctx context.Context, proc *TunnelProcess) (string, string, error) {
	if proc == nil || proc.Output == nil {
		return "", "", nil
	}
	ch := make(chan serialScanResult, 1)
	go func() {
		sc := bufio.NewScanner(proc.Output)
		sc.Buffer(make([]byte, 0, 64*1024), 256*1024)
		var last string
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				last = line
			}
			if serial := ParseADBSerial(line); serial != "" {
				ch <- serialScanResult{serial: serial, lastLine: last}
				return
			}
		}
		err := sc.Err()
		if err == nil && proc.Wait != nil {
			err = proc.Wait()
		}
		ch <- serialScanResult{lastLine: last, err: err}
	}()

	select {
	case res := <-ch:
		return res.serial, res.lastLine, res.err
	case <-ctx.Done():
		if proc.Close != nil {
			_ = proc.Close()
		}
		_ = proc.Output.Close()
		<-ch
		return "", "", ctx.Err()
	}
}

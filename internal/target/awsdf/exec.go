package awsdf

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bmcreations/loupe/internal/cloud"
)

// RunFunc executes a CLI binary with args and optional extra environment
// variables ("KEY=VALUE") and returns captured stdout, stderr, and any error.
type RunFunc func(ctx context.Context, bin string, args []string, env []string) (stdout, stderr string, err error)

// TunnelProcess represents a running device-connect subprocess.
type TunnelProcess interface {
	// Output returns a stream carrying the process's merged stdout and stderr.
	Output() io.ReadCloser
	// Close terminates the process and reaps it. Safe to call multiple times.
	Close() error
}

// StartTunnelFunc starts the device-connect binary with args and optional extra
// environment variables ("KEY=VALUE"). The process must outlive ctx once
// started; callers terminate it via TunnelProcess.Close.
type StartTunnelFunc func(ctx context.Context, bin string, args []string, env []string) (TunnelProcess, error)

// FindAWSCLI locates the AWS CLI binary. An explicit override is checked
// strictly when non-empty; otherwise common Homebrew/system paths (which
// launchd's PATH omits) and PATH are searched. Returns "" when not found.
func FindAWSCLI(override string) string {
	return findBinary(override, "aws", []string{
		"/opt/homebrew/bin/aws",
		"/usr/local/bin/aws",
		"/usr/bin/aws",
	})
}

// FindDeviceConnect locates the AWS Device Connect binary (`device-connect`).
// An explicit override is checked strictly when non-empty; otherwise common
// user, Homebrew, and system bin paths and PATH are searched. Returns "" when
// not found.
func FindDeviceConnect(override string) string {
	var cands []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cands = append(cands,
			filepath.Join(home, ".local", "bin", "device-connect"),
			filepath.Join(home, "bin", "device-connect"),
		)
	}
	cands = append(cands,
		"/opt/homebrew/bin/device-connect",
		"/usr/local/bin/device-connect",
		"/usr/bin/device-connect",
	)
	return findBinary(override, "device-connect", cands)
}

func findBinary(override, name string, candidates []string) string {
	if override = strings.TrimSpace(override); override != "" {
		if isExecutableFile(override) {
			return override
		}
		if !strings.ContainsRune(override, os.PathSeparator) {
			if p, err := exec.LookPath(override); err == nil {
				return p
			}
		}
		return ""
	}
	for _, c := range candidates {
		if isExecutableFile(c) {
			return c
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func defaultRunCLI(ctx context.Context, bin string, args []string, extraEnv []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = cloud.ChildEnv(childEnvPrefixes, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

type execTunnelProcess struct {
	cmd  *exec.Cmd
	pr   *os.File
	done chan struct{}
	once sync.Once
}

func defaultStartTunnel(_ context.Context, bin string, args []string, extraEnv []string) (TunnelProcess, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = cloud.ChildEnv(childEnvPrefixes, extraEnv...)
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	// Parent closes its copy of the write end so pr sees EOF when the child exits.
	_ = pw.Close()

	p := &execTunnelProcess{
		cmd:  cmd,
		pr:   pr,
		done: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *execTunnelProcess) Output() io.ReadCloser { return p.pr }

func (p *execTunnelProcess) Close() error {
	var killErr error
	p.once.Do(func() {
		if p.cmd.Process != nil {
			if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				killErr = err
			}
		}
		_ = p.pr.Close()
		<-p.done
	})
	return killErr
}

// childEnvPrefixes are the loupe environment variables the AWS CLI and
// device-connect see besides the base set (PATH, HOME, proxies, locale).
var childEnvPrefixes = []string{"AWS_"}

// cliFailure extracts the most useful diagnostic line from a failed CLI
// call, sanitized and clipped so raw CLI output never reaches a response.
func cliFailure(stdout, stderr string, runErr error) string {
	return cloud.Sanitize(rawCLIFailure(stdout, stderr, runErr))
}

func rawCLIFailure(stdout, stderr string, runErr error) string {
	for _, text := range []string{stderr, stdout} {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			continue
		}
		lines := strings.Split(trimmed, "\n")
		for _, l := range lines {
			l = strings.TrimSpace(l)
			if strings.Contains(l, "An error occurred") || strings.HasPrefix(l, "Error:") || strings.HasPrefix(l, "error:") {
				return l
			}
		}
		for i := len(lines) - 1; i >= 0; i-- {
			if l := strings.TrimSpace(lines[i]); l != "" {
				return l
			}
		}
	}
	if runErr != nil {
		return runErr.Error()
	}
	return "CLI command failed"
}

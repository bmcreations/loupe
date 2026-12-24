package awsdf

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bmcreations/loupe/internal/cloud"
)

// RunFunc executes a CLI binary with args and optional extra environment
// variables ("KEY=VALUE") and returns captured stdout, stderr, and any error.
// An env entry without "=" names a variable to remove from the child's
// environment instead: loupe's own AWS_ variables are forwarded to the child,
// and a session reserved under the default credential chain must not pick up
// an AWS_PROFILE that was set later.
type RunFunc func(ctx context.Context, bin string, args []string, env []string) (stdout, stderr string, err error)

// Binary names of the AWS Device Farm Device Connect CLI, in discovery order.
// The released binary is devicefarm-connect (github.com/aws/device-connect-devicefarm);
// device-connect is accepted as a fallback for a renamed or older install.
const (
	connectBinaryName       = "devicefarm-connect"
	legacyConnectBinaryName = "device-connect"
)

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

// FindDeviceConnect locates the AWS Device Connect binary: `devicefarm-connect`
// first, then the `device-connect` fallback. An explicit override is checked
// strictly when non-empty; otherwise common user, Homebrew, and system bin
// paths and PATH are searched for each name in turn. Returns "" when neither
// is found.
func FindDeviceConnect(override string) string {
	if strings.TrimSpace(override) != "" {
		return findBinary(override, connectBinaryName, nil)
	}
	for _, name := range []string{connectBinaryName, legacyConnectBinaryName} {
		var cands []string
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cands = append(cands,
				filepath.Join(home, ".local", "bin", name),
				filepath.Join(home, "bin", name),
			)
		}
		cands = append(cands,
			"/opt/homebrew/bin/"+name,
			"/usr/local/bin/"+name,
			"/usr/bin/"+name,
		)
		if p := findBinary("", name, cands); p != "" {
			return p
		}
	}
	return ""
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

// defaultRunCLI runs bin and captures its output in temporary files, not
// pipes. `devicefarm-connect device add` starts a background bridge that
// outlives the command; a daemon that inherits a pipe keeps it open, and
// cmd.Run would wait on that pipe until the bridge exits. A file has no copy
// goroutine to wait for, so Run returns when the command itself does.
func defaultRunCLI(ctx context.Context, bin string, args []string, extraEnv []string) (string, string, error) {
	outF, err := os.CreateTemp("", "loupe-aws-out-*")
	if err != nil {
		return "", "", err
	}
	defer cleanupTemp(outF)
	errF, err := os.CreateTemp("", "loupe-aws-err-*")
	if err != nil {
		return "", "", err
	}
	defer cleanupTemp(errF)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = buildChildEnv(extraEnv)
	cmd.Stdout = outF
	cmd.Stderr = errF
	runErr := cmd.Run()
	return readCapped(outF), readCapped(errF), runErr
}

// defaultRunMemoryCLI runs bin with in-memory pipe buffers so sensitive output
// (such as `aws configure export-credentials`) never touches disk. It is only
// for short-lived commands that do not spawn long-running background daemons.
func defaultRunMemoryCLI(ctx context.Context, bin string, args []string, extraEnv []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = buildChildEnv(extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &cappedWriter{buf: &stdout, limit: maxCLIOutput}
	cmd.Stderr = &cappedWriter{buf: &stderr, limit: maxCLIOutput}
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

type cappedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if rem := w.limit - w.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

// buildChildEnv is the environment a CLI child runs with: loupe's base and
// AWS_ variables, the KEY=VALUE entries of extra on top, and without any
// variable extra names bare (see RunFunc).
func buildChildEnv(extra []string) []string {
	var set []string
	remove := map[string]bool{}
	for _, e := range extra {
		if strings.Contains(e, "=") {
			set = append(set, e)
		} else if e != "" {
			remove[e] = true
		}
	}
	env := cloud.ChildEnv(childEnvPrefixes, set...)
	if len(remove) == 0 {
		return env
	}
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !remove[k] {
			out = append(out, kv)
		}
	}
	return out
}

func cleanupTemp(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// maxCLIOutput bounds how much of a command's output is read back.
const maxCLIOutput = 8 << 20

func readCapped(f *os.File) string {
	b, _ := io.ReadAll(io.NewSectionReader(f, 0, maxCLIOutput))
	return string(b)
}

// childEnvPrefixes are the loupe environment variables the AWS CLI and
// devicefarm-connect see besides the base set (PATH, HOME, proxies, locale).
// devicefarm-connect has no --region or --profile flag: AWS_REGION and
// AWS_PROFILE reach it through the environment.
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
		for i, l := range lines {
			l = strings.TrimSpace(l)
			if !isErrorLine(l) {
				continue
			}
			// devicefarm-connect prints `<bin>: error: <problem>` and then
			// `cause:` and `fix:` lines: keep them with the problem.
			parts := []string{l}
			for _, next := range lines[i+1:] {
				next = strings.TrimSpace(next)
				if strings.HasPrefix(next, "cause:") || strings.HasPrefix(next, "fix:") {
					parts = append(parts, next)
					continue
				}
				if next == "" {
					continue
				}
				break
			}
			return strings.Join(parts, "; ")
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

func isErrorLine(l string) bool {
	return strings.Contains(l, "An error occurred") ||
		strings.HasPrefix(l, "Error:") ||
		strings.HasPrefix(l, "error:") ||
		strings.Contains(l, ": error:")
}

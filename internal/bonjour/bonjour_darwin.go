//go:build darwin

package bonjour

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Package vars so tests can substitute fake binaries and short timings.
var (
	dnsSDBinary  = "/usr/bin/dns-sd"
	scutilBinary = "/usr/sbin/scutil"
	stopGrace    = 2 * time.Second
	restartDelay = 2 * time.Second
)

func startPlatform(ctx context.Context, opts Options) (*Registration, error) {
	instance := opts.Instance
	if strings.TrimSpace(instance) == "" {
		instance = resolveComputerName(ctx)
	}
	localHost := opts.LocalHost
	if strings.TrimSpace(localHost) == "" {
		localHost = resolveLocalHostName(ctx)
	}
	args := BuildArgs(instance, opts.Port, opts.HostID, localHost)
	trace := opts.Trace
	if trace == nil {
		trace = func(map[string]any) {}
	}

	rctx, cancel := context.WithCancel(ctx)
	cmd, err := spawnDNSSD(args)
	if err != nil {
		cancel()
		return nil, err
	}
	trace(map[string]any{"kind": "bonjour", "state": "started", "port": opts.Port})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			waitCh := make(chan error, 1)
			go func(c *exec.Cmd) {
				waitCh <- c.Wait()
			}(cmd)

			select {
			case <-rctx.Done():
				terminateProcess(cmd, waitCh)
				trace(map[string]any{"kind": "bonjour", "state": "stopped"})
				return
			case werr := <-waitCh:
				if rctx.Err() != nil {
					trace(map[string]any{"kind": "bonjour", "state": "stopped"})
					return
				}
				rec := map[string]any{"kind": "bonjour", "state": "exited"}
				if werr != nil {
					rec["error"] = werr.Error()
				}
				trace(rec)
			}

			select {
			case <-rctx.Done():
				return
			case <-time.After(restartDelay):
			}

			next, err := spawnDNSSD(args)
			if err != nil {
				trace(map[string]any{"kind": "bonjour", "state": "error", "error": err.Error()})
				continue
			}
			cmd = next
			trace(map[string]any{"kind": "bonjour", "state": "restarted", "port": opts.Port})
		}
	}()

	var once sync.Once
	return &Registration{
		stop: func() {
			once.Do(func() {
				cancel()
				<-done
			})
		},
		done: done,
	}, nil
}

func spawnDNSSD(args []string) (*exec.Cmd, error) {
	cmd := exec.Command(dnsSDBinary, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func terminateProcess(cmd *exec.Cmd, waitCh <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	err := cmd.Process.Signal(syscall.SIGTERM)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		_ = cmd.Process.Kill()
	}
	timer := time.NewTimer(stopGrace)
	defer timer.Stop()
	select {
	case <-waitCh:
		return
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-waitCh
	}
}

func resolveComputerName(ctx context.Context) string {
	if name := scutilGet(ctx, "ComputerName"); name != "" {
		return name
	}
	if h, err := os.Hostname(); err == nil {
		return stripLocal(h)
	}
	return "loupe"
}

func resolveLocalHostName(ctx context.Context) string {
	if name := scutilGet(ctx, "LocalHostName"); name != "" {
		return name
	}
	if h, err := os.Hostname(); err == nil {
		return stripLocal(h)
	}
	return ""
}

func scutilGet(ctx context.Context, key string) string {
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, scutilBinary, "--get", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func stripLocal(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimSuffix(h, ".")
	if strings.HasSuffix(strings.ToLower(h), ".local") {
		h = h[:len(h)-len(".local")]
	}
	return h
}

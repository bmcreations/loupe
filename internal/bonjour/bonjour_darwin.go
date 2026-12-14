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
	proc, err := spawnDNSSD(args)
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
			}(proc.cmd)

			select {
			case <-rctx.Done():
				terminateProcess(proc, waitCh)
				trace(map[string]any{"kind": "bonjour", "state": "stopped"})
				return
			case werr := <-waitCh:
				proc.closePipe()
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

			for {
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
				proc = next
				trace(map[string]any{"kind": "bonjour", "state": "restarted", "port": opts.Port})
				break
			}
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

// parentWatchScript runs dns-sd under a lightweight POSIX shell supervisor that
// monitors fd 3 (the read end of a pipe whose write end is held exclusively by
// loupe). If loupe exits suddenly (e.g. SIGKILL or crash), the kernel closes
// the write end, fd 3 hits EOF, and the watcher sends SIGTERM (and SIGKILL
// after a brief grace) to dns-sd so no orphan advertisement survives.
const parentWatchScript = `
stopped=0
child=""
watcher=""
on_term() {
	stopped=1
	[ -n "$child" ] && kill -TERM "$child" 2>/dev/null
}
trap on_term TERM INT
[ "$stopped" -ne 0 ] && exit 0
"$@" </dev/null 3<&- &
child=$!
if [ "$stopped" -ne 0 ]; then
	kill -TERM "$child" 2>/dev/null
fi
(
	trap - TERM INT
	while IFS= read -r _; do :; done <&3
	exec 3<&-
	kill -TERM "$child" 2>/dev/null
	i=0
	while [ "$i" -lt 20 ]; do
		kill -0 "$child" 2>/dev/null || exit 0
		sleep 0.1
		i=$((i + 1))
	done
	kill -KILL "$child" 2>/dev/null
) &
watcher=$!
exec 3<&-
status=0
while :; do
	wait "$child"
	status=$?
	kill -0 "$child" 2>/dev/null || break
done
child=""
kill -TERM "$watcher" 2>/dev/null
wait "$watcher" 2>/dev/null
exit "$status"
`

type dnsSDProcess struct {
	cmd       *exec.Cmd
	lifeWrite *os.File
	closeOnce sync.Once
}

func (p *dnsSDProcess) closePipe() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.lifeWrite != nil {
			_ = p.lifeWrite.Close()
		}
	})
}

func spawnDNSSD(args []string) (*dnsSDProcess, error) {
	bin, err := exec.LookPath(dnsSDBinary)
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	shArgs := make([]string, 0, len(args)+4)
	shArgs = append(shArgs, "-c", parentWatchScript, "--", bin)
	shArgs = append(shArgs, args...)
	cmd := exec.Command("/bin/sh", shArgs...)
	cmd.ExtraFiles = []*os.File{pr}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	_ = pr.Close()
	return &dnsSDProcess{cmd: cmd, lifeWrite: pw}, nil
}

func terminateProcess(proc *dnsSDProcess, waitCh <-chan error) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	defer proc.closePipe()
	err := proc.cmd.Process.Signal(syscall.SIGTERM)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL)
	}
	timer := time.NewTimer(stopGrace)
	defer timer.Stop()
	select {
	case <-waitCh:
		return
	case <-timer.C:
		_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL)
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

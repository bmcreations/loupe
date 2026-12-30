//go:build !windows

package autostart

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const connectionRefused = syscall.ECONNREFUSED

func lockStart(ctx context.Context, f *os.File) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

type service struct {
	name, log    string
	check, start []string
}

func (s *service) Name() string { return s.name }
func (s *service) Log() string  { return s.log }
func (s *service) Applies(ctx context.Context) (bool, error) {
	out, err := exec.CommandContext(ctx, s.check[0], s.check[1:]...).Output()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) || errors.Is(err, exec.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if s.name == "launchd" {
		for _, line := range strings.Split(string(out), "\n") {
			if path, ok := strings.CutPrefix(strings.TrimSpace(line), "stderr path = "); ok {
				s.log = path
				break
			}
		}
	}
	return true, nil
}

func (s *service) Start(ctx context.Context, _ Options) error {
	return exec.CommandContext(ctx, s.start[0], s.start[1:]...).Run()
}

func platformStarters(port string) []Starter {
	var starters []Starter
	// A service listens on its configured port. Never wake it for a spare port.
	if port == "18456" {
		if runtime.GOOS == "darwin" {
			job := fmt.Sprintf("gui/%d/dev.bmcreations.loupe", os.Getuid())
			starters = append(starters, &service{"launchd", "loupe-run.log", []string{"launchctl", "print", job}, []string{"launchctl", "kickstart", job}})
		}
		if brew, err := exec.LookPath("brew"); err == nil {
			log := filepath.Join(filepath.Dir(filepath.Dir(brew)), "var", "log", "loupe.log")
			starters = append(starters, &service{"brew services", log, []string{brew, "list", "--formula", "loupe"}, []string{brew, "services", "start", "loupe"}})
		}
	}
	return append(starters, detached{})
}

type detached struct{}

func (detached) Name() string                          { return "detached loupe" }
func (detached) Applies(context.Context) (bool, error) { return true, nil }
func (detached) Log() string {
	return filepath.Join(os.Getenv("HOME"), "Library", "Logs", "loupe", "autostart.log")
}

func (d detached) Start(ctx context.Context, opts Options) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.Log()), 0700); err != nil {
		return err
	}
	log, err := os.OpenFile(d.Log(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	u, err := url.Parse(opts.URL)
	if err != nil {
		return err
	}
	host := "127.0.0.1"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		host = ip.String()
	}
	cmd := exec.Command(exe, "-addr", net.JoinHostPort(host, u.Port()))
	// A client may be using a paired or shared credential. It must never
	// become the master token of a new daemon.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "LOUPE_TOKEN=") })
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Dir = filepath.Dir(d.Log())
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := cmd.Process.Release(); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		fmt.Fprintln(os.Stderr, "Started loupe in the background. To run it as a service, use brew services start loupe.")
	} else {
		fmt.Fprintln(os.Stderr, "Started loupe in the background. Log:", d.Log())
	}
	return nil
}

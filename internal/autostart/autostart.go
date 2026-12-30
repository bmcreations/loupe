// Package autostart starts a loupe server on this machine when none is
// running, for `loupe start`, `loupe mcp` and the editor extension. Only the
// interface exists so far: Ensure starts nothing.
package autostart

import (
	"context"
	"errors"
	"time"
)

const (
	// DefaultURL is the server Ensure looks for when Options.URL is empty.
	DefaultURL = "https://localhost:18456"
	// DefaultWait is how long a started server has to answer /healthz.
	DefaultWait = 20 * time.Second
	// DisableEnv set to "0" turns starting off.
	DisableEnv = "LOUPE_AUTOSTART"
)

var (
	// ErrNotImplemented is every Ensure until the package is built.
	ErrNotImplemented = errors.New("autostart: not implemented")
	// ErrDisabled: nothing is running and DisableEnv is "0".
	ErrDisabled = errors.New("autostart: turned off by " + DisableEnv + "=0")
	// ErrNotLoopback: nothing answers at a URL that is not this machine.
	ErrNotLoopback = errors.New("autostart: only a server on this machine can be started")
	// ErrPortHeld completes "port 18456 is ...".
	ErrPortHeld = errors.New("held by something that is not loupe")
)

// Options says which server to look for.
type Options struct {
	// URL is the server's base URL. Empty is DefaultURL.
	URL string
	// Token reads the started server's /api/version. It is sent as a bearer
	// header, and never appears in an error or a log.
	Token string
	// Wait is how long a started server has to answer. Zero is DefaultWait.
	Wait time.Duration
}

// Result is the server that answered.
type Result struct {
	// URL is where it answers, which is http when https did not.
	URL string
	// Started is false when it was already running.
	Started bool
	// Starter and Log are the Starter's name and log, set when Started.
	Starter string
	Log     string
}

// Starter is one way to start loupe. Ensure uses the first that applies:
// the launchd job, the Homebrew service, then a detached process.
type Starter interface {
	// Name is shown to the person, in errors too.
	Name() string
	// Applies reports whether this machine is set up for it.
	Applies(ctx context.Context) (bool, error)
	// Start asks for a start and returns without waiting for /healthz.
	Start(ctx context.Context, opts Options) error
	// Log is the file its server logs to.
	Log() string
}

// Ensure returns the server at opts.URL, starting one first if nothing
// answers there and the URL is this machine's.
func Ensure(ctx context.Context, opts Options) (Result, error) {
	return Result{}, ErrNotImplemented
}

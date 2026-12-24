//go:build unix

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func probeSignalContext(live bool) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	if !live || signal.Ignored(syscall.SIGPIPE) {
		return ctx, stop
	}
	// A closed report pipe must not terminate the process before release.
	signal.Ignore(syscall.SIGPIPE)
	return ctx, func() {
		signal.Reset(syscall.SIGPIPE)
		stop()
	}
}

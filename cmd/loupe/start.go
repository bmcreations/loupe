package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/bmcreations/loupe/internal/autostart"
	"github.com/bmcreations/loupe/internal/httpapi"
)

func init() { httpapi.AddCapability(httpapi.CapAutostart) }

func runStart(args []string) int {
	fs := flag.NewFlagSet("loupe start", flag.ContinueOnError)
	addr := fs.String("url", mcpURL(), "loopback loupe server URL")
	wait := fs.Duration("wait", autostart.DefaultWait, "time to wait for the server to answer")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *wait <= 0 {
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := autostart.Ensure(ctx, autostart.Options{URL: *addr, Wait: *wait, ReadToken: func() (string, error) { return mcpToken("") }})
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe start:", err)
		return 1
	}
	fmt.Println(r.URL)
	return 0
}

// Read the token after probing: on a fresh install the first server writes it.
// tr, when set, carries the probes and keeps their connection for the caller
// (autostart.Options.Transport).
func clientEndpoint(ctx context.Context, addr, tokenFlag string, starters []autostart.Starter, tr *http.Transport) (string, string, error) {
	r, err := autostart.Ensure(ctx, autostart.Options{
		URL: addr, Starters: starters, AllowProxy: true, Transport: tr,
		ReadToken: func() (string, error) { return mcpToken(tokenFlag) },
	})
	if err == nil {
		addr = r.URL
	} else if !errors.Is(err, autostart.ErrNotLoopback) {
		return "", "", err
	}
	token, err := mcpToken(tokenFlag)
	return addr, token, err
}

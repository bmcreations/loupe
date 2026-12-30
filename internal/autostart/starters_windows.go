package autostart

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const connectionRefused = windows.WSAECONNREFUSED

// The distribution builds for Windows but cannot run a server there.
func lockStart(context.Context, *os.File) error {
	return errors.New("loupe autostart requires macOS or Linux")
}
func platformStarters(string) []Starter { return nil }

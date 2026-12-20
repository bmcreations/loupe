package android

import (
	"errors"
	"os"
	"syscall"
)

// lockPort takes no lock on Windows: this loupe alone keeps the pairs it
// reserves, as before the lock files.
func lockPort(string, int) (*os.File, bool, error) {
	return nil, false, nil
}

// wsaeConnRefused is WSAECONNREFUSED, which the syscall package does not name.
const wsaeConnRefused = syscall.Errno(10061)

// connRefused reports whether a dial failed because nothing listens.
func connRefused(err error) bool {
	return errors.Is(err, wsaeConnRefused) || errors.Is(err, syscall.ECONNREFUSED)
}

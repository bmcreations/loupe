//go:build !windows

package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openWalked opens a file the walk saw as regular. O_NOFOLLOW refuses a link
// swapped in for it, and O_NONBLOCK keeps a FIFO swapped in from blocking the
// open, which no context can interrupt. The caller still checks the open file
// is the one walked.
func openWalked(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s changed while zipping: now a link", path)
	}
	return f, err
}

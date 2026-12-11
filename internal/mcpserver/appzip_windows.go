//go:build windows

package mcpserver

import "os"

// openWalked opens a file the walk saw as regular. The caller checks the open
// file is the one walked.
func openWalked(path string) (*os.File, error) {
	return os.Open(path)
}

//go:build unix

package cloud

import (
	"errors"
	"os"
	"syscall"
)

func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

func checkPrivateMode(fi os.FileInfo) error {
	if fi.Mode().Perm()&0o077 != 0 {
		return errors.New("permissions allow group or other access; chmod 600 it")
	}
	return nil
}

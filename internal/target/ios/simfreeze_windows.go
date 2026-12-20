//go:build windows

package ios

import (
	"errors"
	"os"
	"syscall"
)

// Simulators run only on a Mac. These keep the package building elsewhere,
// and fail any freeze, thaw or lock that is somehow reached.
var errNoFreeze = errors.New("simulator freeze needs macOS")

var sigStop, sigCont = syscall.Signal(17), syscall.Signal(19)

func killPID(int, syscall.Signal) error { return errNoFreeze }

func pidExists(int) bool { return false }

func tryFlock(*os.File, bool) (bool, error) { return false, errNoFreeze }

func funlock(*os.File) {}

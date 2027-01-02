package iosapp

import "os"

// tryLockFile always succeeds: nothing here runs on Windows, see checkMac.
func tryLockFile(*os.File) (bool, error) { return true, nil }

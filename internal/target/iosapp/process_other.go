//go:build !darwin

package iosapp

import (
	"io/fs"
	"os"
)

func processes() ([]process, error) { return nil, nil }

func processByID(int) (process, bool) { return process{}, false }

func canAdd(*os.Root) error { return nil }

func systemLink(*os.Root, fs.FileInfo) bool { return false }

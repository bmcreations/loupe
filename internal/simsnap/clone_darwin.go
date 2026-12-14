//go:build darwin

package simsnap

import "golang.org/x/sys/unix"

// cloneDir creates an APFS copy-on-write clone of src at dst in a single
// clonefile(2) syscall. dst must not exist.
func cloneDir(src, dst string) error {
	return unix.Clonefile(src, dst, 0)
}

// swapDirs atomically exchanges two existing paths on APFS using renamex_np(RENAME_SWAP).
func swapDirs(a, b string) error {
	return unix.RenamexNp(a, b, unix.RENAME_SWAP)
}

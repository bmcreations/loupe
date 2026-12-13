//go:build !unix

package cloud

import "os"

// Windows has no O_NOFOLLOW; the Lstat and SameFile checks in
// readFileNoFollow still refuse a link at the path.
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }

// Windows mode bits are synthetic, so a permission check would refuse every
// file. Access there is governed by the profile directory's ACL.
func checkPrivateMode(os.FileInfo) error { return nil }

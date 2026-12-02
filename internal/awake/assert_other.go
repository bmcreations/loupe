//go:build !darwin && !linux

package awake

// System does nothing off macOS and Linux, where loupe has no sleep to
// prevent.
func System() (release func(), err error) { return func() {}, nil }

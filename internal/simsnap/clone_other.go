//go:build !darwin

package simsnap

func cloneDir(src, dst string) error {
	return ErrUnsupported
}

func swapDirs(a, b string) error {
	return ErrUnsupported
}

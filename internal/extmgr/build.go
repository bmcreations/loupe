package extmgr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Build runs `go build -o <bin>.tmp-<random> .` in src and renames the result
// to bin, so bin is whole or absent. env overlays loupe's environment for go,
// and go is looked for on env's PATH, then loupe's. A failed build's error
// carries the last 40 lines of go's output.
func Build(ctx context.Context, run RunFunc, env []string, src, bin string) error {
	if run == nil {
		run = defaultRun
	}
	goBin, err := (&Fetcher{Env: env}).find("go")
	if err != nil {
		return fmt.Errorf("loupe needs go to build %s, and go is not on the PATH", filepath.Base(bin))
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	tmp := bin + ".tmp-" + randomSuffix()
	out, err := run(ctx, src, overlayEnv(os.Environ(), env), goBin, "build", "-o", tmp, ".")
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("go build failed: %v\n%s", err, lastLines(out, 40))
	}
	if err := os.Rename(tmp, bin); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

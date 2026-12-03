//go:build !linux

package android

import (
	"context"
	"os/exec"
	"strconv"
	"time"
)

func readProcesses(ctx context.Context) ([]process, error) {
	return psProcesses(ctx)
}

// serverListener names the process listening on the adb server port, or
// returns 0 if nothing is.
func serverListener(ctx context.Context, port int) (int, string) {
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(lctx, "lsof", "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN", "-Fpc").Output()
	if err != nil {
		return 0, ""
	}
	return parseLsofListener(string(out))
}

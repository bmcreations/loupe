package android

import "context"

// readProcesses reads /proc, so a host without procps installed still finds
// its emulators.
func readProcesses(ctx context.Context) ([]process, error) {
	return procProcesses(ctx, "/proc")
}

// serverListener names the process listening on the adb server port, or
// returns 0 if nothing this user can see is. It reads /proc, so it needs no
// lsof.
func serverListener(ctx context.Context, port int) (int, string) {
	return procListener(ctx, "/proc", port)
}

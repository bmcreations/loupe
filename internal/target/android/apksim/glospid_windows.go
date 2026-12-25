//go:build windows

package apksim

// pidAlive cannot probe a process id here, so it trusts apksim's answer.
func pidAlive(int) bool { return true }

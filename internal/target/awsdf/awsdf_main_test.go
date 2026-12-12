package awsdf

import (
	"context"
	"os"
	"testing"
)

// TestMain keeps the suite off the real adb and off loupe's process-wide
// bridge registry: a driver built without the test hooks would otherwise list
// this machine's devices and register in the shared registry. Tests that
// exercise either pass their own hook or the real one explicitly.
func TestMain(m *testing.M) {
	defaultRegisterBridge = func(string, func() bool) func() { return func() {} }
	defaultLocalADB = func(string) func(ctx context.Context) ([]string, error) {
		return func(context.Context) ([]string, error) { return nil, nil }
	}
	os.Exit(m.Run())
}

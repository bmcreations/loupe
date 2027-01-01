package android

import (
	"context"
	"fmt"
	"strings"
)

// ClearAppData belongs only to an AVD. Its old port may now be serving
// another emulator, so check the guest's name again before clearing.
func (e *Emulator) ClearAppData(ctx context.Context, pkg string) error {
	in, done, err := e.runningWithin(ctx)
	if err != nil {
		return err
	}
	defer done()
	d := in.Info()
	if !d.Emulator || !d.Ready() || !strings.HasPrefix(d.Serial, "emulator-") {
		return fmt.Errorf("no running emulator for %s", e.ID())
	}
	name, err := e.adb.AVDName(ctx, d.Serial)
	if err != nil || name == "" || name != e.AVD() || e.current() != in {
		return fmt.Errorf("cannot verify running AVD %s", e.ID())
	}
	return clearPackage(ctx, func(ctx context.Context, args ...string) (string, error) {
		return e.adb.Shell(ctx, d.Serial, args...)
	}, pkg)
}

func clearPackage(ctx context.Context, sh shellFunc, pkg string) error {
	if !ValidPackageName(pkg) {
		return fmt.Errorf("invalid Android package")
	}
	out, err := sh(ctx, "pm", "clear", ShellQuote(pkg))
	if err != nil {
		return fmt.Errorf("pm clear: %w", err)
	}
	if strings.TrimSpace(out) != "Success" {
		return fmt.Errorf("pm clear %s: %s", pkg, strings.TrimSpace(out))
	}
	return nil
}

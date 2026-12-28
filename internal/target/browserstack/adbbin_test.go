package browserstack

import (
	"context"
	"errors"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

func adbPreflightDriver(look func(string) (string, error), bin string) *Driver {
	return NewDriver(Config{
		ADBBin:   bin,
		FindCLI:  func() string { return "/usr/local/bin/browserstack" },
		Getenv:   mapEnv(map[string]string{EnvUsername: testUser, EnvAccessKey: testSecret}),
		Runner:   versionRunner{out: MinCLIVersion},
		LookPath: look,
	})
}

func TestConfiguredADBBinReachesPreflight(t *testing.T) {
	const custom = "/opt/sdk/platform-tools/adb"
	var got []string
	drv := adbPreflightDriver(func(name string) (string, error) {
		got = append(got, name)
		if name == custom {
			return custom, nil
		}
		return "", errors.New("not found")
	}, custom)
	if err := drv.Preflight(context.Background(), s23Request()); err != nil {
		t.Fatalf("Preflight with the configured adb: %v", err)
	}
	if len(got) != 1 || got[0] != custom {
		t.Fatalf("adb lookup = %q, want %q", got, custom)
	}
}

func TestNoADBBinLooksUpPATH(t *testing.T) {
	var got []string
	drv := adbPreflightDriver(func(name string) (string, error) {
		got = append(got, name)
		return "/usr/bin/adb", nil
	}, "")
	if err := drv.Preflight(context.Background(), s23Request()); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(got) != 1 || got[0] != "adb" {
		t.Fatalf("adb lookup = %q, want adb on PATH", got)
	}
}

func TestMissingConfiguredADBBinIsNotInstalled(t *testing.T) {
	drv := adbPreflightDriver(func(string) (string, error) {
		return "", errors.New("not found")
	}, "/missing/adb")
	if err := drv.Preflight(context.Background(), s23Request()); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("Preflight = %v, want ErrNotInstalled", err)
	}
}

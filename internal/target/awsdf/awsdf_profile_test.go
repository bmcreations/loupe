package awsdf

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

// effectiveEnv is the environment the child process really gets: the
// production construction (buildChildEnv) applied to a recorded call's extra
// entries, under the test process's own environment.
func effectiveEnv(c cliCall) []string { return buildChildEnv(c.env) }

func envValue(env []string, key string) (string, bool) {
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func TestBuildChildEnvRemovesNamedVariables(t *testing.T) {
	t.Setenv("AWS_PROFILE", "profile-b")
	t.Setenv("AWS_DEFAULT_PROFILE", "profile-c")
	t.Setenv("AWS_REGION", "eu-west-1")

	env := buildChildEnv([]string{"AWS_REGION=us-west-2", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"})
	for _, k := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
		if v, ok := envValue(env, k); ok {
			t.Errorf("%s=%q survived its removal", k, v)
		}
	}
	if v, _ := envValue(env, "AWS_REGION"); v != "us-west-2" {
		t.Errorf("AWS_REGION = %q, want the explicit value to win", v)
	}

	env = buildChildEnv([]string{"AWS_PROFILE=named"})
	if v, _ := envValue(env, "AWS_PROFILE"); v != "named" {
		t.Errorf("AWS_PROFILE = %q, want named", v)
	}
	// Nothing to remove: the inherited profile still reaches the child.
	env = buildChildEnv(nil)
	if v, _ := envValue(env, "AWS_PROFILE"); v != "profile-b" {
		t.Errorf("inherited AWS_PROFILE = %q, want profile-b", v)
	}
}

// A real subprocess, not a RunFunc fake.
func TestDefaultRunCLIRemovesInheritedProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a /bin/sh script")
	}
	t.Setenv("AWS_PROFILE", "profile-b")
	t.Setenv("AWS_DEFAULT_PROFILE", "profile-c")
	bin := filepath.Join(t.TempDir(), "dump")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, _, err := defaultRunCLI(context.Background(), bin, nil, []string{"AWS_REGION=us-west-2", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "AWS_PROFILE=") || strings.Contains(out, "AWS_DEFAULT_PROFILE=") {
		t.Fatalf("child env still names a profile:\n%s", out)
	}
	if !strings.Contains(out, "AWS_REGION=us-west-2") {
		t.Fatalf("child env lost the region:\n%s", out)
	}
}

func TestResolveConfigReadsAWSDefaultProfile(t *testing.T) {
	drv := NewDriver(Config{Getenv: func(k string) string {
		if k == "AWS_DEFAULT_PROFILE" {
			return "only-default"
		}
		return ""
	}})
	if got := drv.resolveConfig().profile; got != "only-default" {
		t.Fatalf("profile = %q, want AWS_DEFAULT_PROFILE to count when AWS_PROFILE is unset", got)
	}
}

// Finding 3: a session reserved under the default credential chain must be
// driven with no profile at all, even when AWS_PROFILE / AWS_DEFAULT_PROFILE
// name another account by the time it is released or reconnected.
func TestExplicitDefaultProfileIgnoresLaterProfileEnv(t *testing.T) {
	t.Setenv("AWS_PROFILE", "profile-b")
	t.Setenv("AWS_DEFAULT_PROFILE", "profile-c")
	getenv := func(k string) string {
		switch k {
		case "AWS_PROFILE":
			return "profile-b"
		case "AWS_DEFAULT_PROFILE":
			return "profile-c"
		}
		return ""
	}
	withEnv := func(c *Config) { c.Getenv = getenv }

	assertNoProfile := func(t *testing.T, calls []cliCall) {
		t.Helper()
		if len(calls) == 0 {
			t.Fatal("no CLI call recorded")
		}
		for _, c := range calls {
			env := effectiveEnv(c)
			for _, k := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
				if v, ok := envValue(env, k); ok {
					t.Errorf("%s %v ran with %s=%q", c.bin, c.args, k, v)
				}
			}
			if c.bin == fakeAWSBin && contains(c.args, "--profile") {
				t.Errorf("aws ran with a --profile flag: %v", c.args)
			}
		}
	}

	t.Run("release", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, devices: []fakeDevice{{serial: "12345DFDEVICE", arn: testSessionARN}}}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": ""}}
		if err := f.driver(withEnv).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		if n := len(f.awsStopsSnapshot()); n != 1 {
			t.Fatalf("aws stops = %d", n)
		}
		assertNoProfile(t, f.snapshot())
	})

	t.Run("connect after a restart", func(t *testing.T) {
		f := &bridgeFake{}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": ""}}
		// A fresh driver, as after a restart: only the stored reservation
		// remembers that the session used the default chain.
		h, err := f.driver(withEnv).Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		assertNoProfile(t, f.snapshot())
	})

	t.Run("a named reserved profile is still passed", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": "profile-a"}}
		if err := f.driver(withEnv).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		for _, c := range f.snapshot() {
			if c.bin == fakeDCBin {
				if v, _ := envValue(effectiveEnv(c), "AWS_PROFILE"); v != "profile-a" {
					t.Errorf("%v ran with AWS_PROFILE=%q", c.args, v)
				}
			}
		}
		if stop := f.awsStopsSnapshot()[0]; stop.args[0] != "--profile" || stop.args[1] != "profile-a" {
			t.Errorf("stop args = %v", stop.args)
		}
	})

	t.Run("a record from before the key existed keeps the compatibility fallback", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true}
		res := cloud.TunnelReservation{SessionID: testSessionARN}
		if err := f.driver(withEnv).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		for _, c := range f.snapshot() {
			if c.bin == fakeDCBin {
				if v, _ := envValue(effectiveEnv(c), "AWS_PROFILE"); v != "profile-b" {
					t.Errorf("%v ran with AWS_PROFILE=%q, want the current profile-b", c.args, v)
				}
			}
		}
	})
}

package awsdf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	testProjectARN  = "arn:aws:devicefarm:us-west-2:123456789012:project:070fc3ca-7ec1-4741-9c1f-d3e044efc506"
	testProjectARN2 = "arn:aws:devicefarm:us-west-2:123456789012:project:11111111-2222-3333-4444-555555555555"
	testDeviceARN   = "arn:aws:devicefarm:us-west-2::device:A1B2C3D4E5F678901234567890ABCDEF"
	testDeviceARN2  = "arn:aws:devicefarm:us-west-2:123456789012:device:private-pixel-9"
	testSessionARN  = "arn:aws:devicefarm:us-west-2:123456789012:session:070fc3ca-7ec1-4741-9c1f-d3e044efc506/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

type cliCall struct {
	bin  string
	args []string
	env  []string
}

func emptyEnv(string) string { return "" }

func fakeFinder(path string) func(string) string {
	return func(string) string { return path }
}

func TestMeta(t *testing.T) {
	drv := NewDriver(Config{Getenv: emptyEnv})
	meta := drv.Meta()
	if meta.ID != "aws" {
		t.Fatalf("ID = %q, want aws", meta.ID)
	}
	if meta.Label != "AWS Device Farm" {
		t.Fatalf("Label = %q, want AWS Device Farm", meta.Label)
	}
	if meta.Kind != cloud.KindADBTunnel {
		t.Fatalf("Kind = %q, want %q", meta.Kind, cloud.KindADBTunnel)
	}
	if !reflect.DeepEqual(meta.Platforms, []string{"android"}) {
		t.Fatalf("Platforms = %v, want [android]", meta.Platforms)
	}
	if !reflect.DeepEqual(meta.AuthModes, []cloud.AuthMode{cloud.AuthCLI}) {
		t.Fatalf("AuthModes = %v, want [cli]", meta.AuthModes)
	}
	if meta.ScopeLabel != "AWS Device Farm project ARN" {
		t.Fatalf("ScopeLabel = %q", meta.ScopeLabel)
	}
	if !reflect.DeepEqual(meta.Regions, []string{"us-west-2"}) {
		t.Fatalf("Regions = %v, want [us-west-2]", meta.Regions)
	}
}

func TestValidation(t *testing.T) {
	validProjects := []string{
		testProjectARN,
		"arn:aws-us-gov:devicefarm:us-gov-west-1:123456789012:project:abc_123-XYZ",
	}
	for _, s := range validProjects {
		if !ValidProjectARN(s) {
			t.Errorf("ValidProjectARN(%q) = false, want true", s)
		}
	}
	invalidProjects := []string{
		"",
		testDeviceARN,
		testSessionARN,
		"--project-arn=" + testProjectARN,
		testProjectARN + ";rm -rf /",
		testProjectARN + " extra",
		"arn:aws:devicefarm:us-west-2::project:no-account",
		"arn:aws:s3:us-west-2:123456789012:project:wrong-service",
		"arn:aws:devicefarm:us-west-2:123456789012:project:bad/slash",
	}
	for _, s := range invalidProjects {
		if ValidProjectARN(s) {
			t.Errorf("ValidProjectARN(%q) = true, want false", s)
		}
	}

	validDevices := []string{testDeviceARN, testDeviceARN2}
	for _, s := range validDevices {
		if !ValidDeviceARN(s) {
			t.Errorf("ValidDeviceARN(%q) = false, want true", s)
		}
	}
	invalidDevices := []string{
		"",
		testProjectARN,
		testSessionARN,
		"-device",
		testDeviceARN + "$(id)",
		testDeviceARN + "\nfoo",
		"arn:aws:devicefarm:us-west-2:12345:device:short-account",
	}
	for _, s := range invalidDevices {
		if ValidDeviceARN(s) {
			t.Errorf("ValidDeviceARN(%q) = true, want false", s)
		}
	}

	validSessions := []string{
		testSessionARN,
		"arn:aws:devicefarm:us-west-2:123456789012:session:proj-1/sess-1/00000",
		"arn:aws:aatp:us-west-2:123456789012:session:proj-1/sess-1/00000",
		"arn:aws:devicefarm:us-west-2:123456789012:remote-access-session:abc-123",
	}
	for _, s := range validSessions {
		if !ValidSessionARN(s) {
			t.Errorf("ValidSessionARN(%q) = false, want true", s)
		}
	}
	invalidSessions := []string{
		"",
		testProjectARN,
		testDeviceARN,
		"arn:aws:devicefarm:us-west-2:123456789012:session:../escape",
		"arn:aws:devicefarm:us-west-2:123456789012:session:a/b/c/d/e",
		testSessionARN + " --flag",
	}
	for _, s := range invalidSessions {
		if ValidSessionARN(s) {
			t.Errorf("ValidSessionARN(%q) = true, want false", s)
		}
	}

	for _, ok := range []string{"default", "dev-us", "alice@corp.io", "role_1:admin"} {
		if !ValidProfile(ok) {
			t.Errorf("ValidProfile(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "-flag", "--profile", "has space", "a;b", "a/b", strings.Repeat("a", 65)} {
		if ValidProfile(bad) {
			t.Errorf("ValidProfile(%q) = true, want false", bad)
		}
	}

	for _, ok := range []string{"us-west-2", "us-east-1", "us-gov-west-1", "ap-southeast-2"} {
		if !ValidRegion(ok) {
			t.Errorf("ValidRegion(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "US-WEST-2", "-us-west-2", "us-west-2;id", "us-west"} {
		if ValidRegion(bad) {
			t.Errorf("ValidRegion(%q) = true, want false", bad)
		}
	}

	for s, want := range map[string]bool{
		"12345DFDEVICE": true, "emulator-5554": true, "a.b_c-1": true,
		// The bridge reports a plain serial, never host:port (aws.md: "It is
		// not localhost:<port>"); a ':' or a leading '.'/'-'/'_' is refused.
		"localhost:5555": false, "127.0.0.1:7001": false, "a:b": false,
		".hidden": false, "_x": false, strings.Repeat("a", 65): false,
		"": false, "-s": false, "--flag": false, "a b": false, "a;b": false, "x$(id)": false,
	} {
		if got := ValidADBSerial(s); got != want {
			t.Errorf("ValidADBSerial(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestFindBinaries(t *testing.T) {
	dir := t.TempDir()
	awsFile := filepath.Join(dir, "aws")
	dcFile := filepath.Join(dir, "devicefarm-connect")
	for _, f := range []string{awsFile, dcFile} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if got := FindAWSCLI(awsFile); got != awsFile {
		t.Fatalf("FindAWSCLI(valid) = %q, want %q", got, awsFile)
	}
	if got := FindAWSCLI(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("FindAWSCLI(missing) = %q, want empty", got)
	}
	if got := FindAWSCLI(dir); got != "" {
		t.Fatalf("FindAWSCLI(dir) = %q, want empty", got)
	}
	if got := FindDeviceConnect(dcFile); got != dcFile {
		t.Fatalf("FindDeviceConnect(valid) = %q, want %q", got, dcFile)
	}
	if got := FindDeviceConnect(filepath.Join(dir, "missing-dc")); got != "" {
		t.Fatalf("FindDeviceConnect(missing) = %q, want empty", got)
	}
}

// The real binary is devicefarm-connect (v1.0.0). The old name stays a
// fallback, and the new one wins when both are on PATH.
func TestFindDeviceConnectPrefersDevicefarmConnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH lookup of extensionless scripts is unix-only")
	}
	write := func(dir, name string) string {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return f
	}
	home := t.TempDir() // keeps the well-known install dirs of this machine out of the way
	t.Setenv("HOME", home)

	t.Run("legacy name alone is found", func(t *testing.T) {
		dir := t.TempDir()
		legacy := write(dir, "device-connect")
		t.Setenv("PATH", dir)
		got := FindDeviceConnect("")
		if filepath.Dir(got) != dir {
			t.Skipf("found %q from a system install dir; PATH fallback not observable here", got)
		}
		if got != legacy {
			t.Fatalf("FindDeviceConnect = %q, want the legacy binary %q", got, legacy)
		}
	})

	t.Run("both names: devicefarm-connect wins", func(t *testing.T) {
		dir := t.TempDir()
		write(dir, "device-connect")
		want := write(dir, "devicefarm-connect")
		t.Setenv("PATH", dir)
		got := FindDeviceConnect("")
		if filepath.Dir(got) != dir {
			t.Skipf("found %q from a system install dir; PATH order not observable here", got)
		}
		if got != want {
			t.Fatalf("FindDeviceConnect = %q, want the devicefarm-connect binary %q", got, want)
		}
	})

	t.Run("install dir beats the legacy name on PATH", func(t *testing.T) {
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		want := write(binDir, "devicefarm-connect")
		pathDir := t.TempDir()
		write(pathDir, "device-connect")
		t.Setenv("PATH", pathDir)
		if got := FindDeviceConnect(""); got != want {
			t.Fatalf("FindDeviceConnect = %q, want %q", got, want)
		}
	})
}

func TestAccountStates(t *testing.T) {
	t.Run("missing both CLIs", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS:     fakeFinder(""),
			FindConnect: fakeFinder(""),
			Getenv:      emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})
		acct := drv.Account(context.Background())
		if acct.CLIInstalled {
			t.Fatalf("CLIInstalled = true, want false")
		}
		if !strings.Contains(acct.CLIUpgrade, "aws") || !strings.Contains(acct.CLIUpgrade, "devicefarm-connect") {
			t.Fatalf("CLIUpgrade = %q, expected aws and devicefarm-connect instructions", acct.CLIUpgrade)
		}
		if acct.Region != "us-west-2" {
			t.Fatalf("Region = %q, want us-west-2", acct.Region)
		}
		if called {
			t.Fatalf("CLI runner should not be called when aws CLI is missing")
		}
	})

	t.Run("aws installed but devicefarm-connect missing", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder(""),
			Getenv:      emptyEnv,
			RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
				if len(args) >= 2 && args[0] == "sts" {
					return `{"UserId":"AIDA123","Account":"123456789012","Arn":"arn:aws:sts::123456789012:assumed-role/DevAdmin/alice@example.com"}`, "", nil
				}
				if len(args) >= 2 && args[0] == "devicefarm" && args[1] == "list-projects" {
					return fmt.Sprintf(`{"projects":[{"arn":%q,"name":"App"}]}`, testProjectARN), "", nil
				}
				return "", "unexpected call", errors.New("unexpected")
			},
		})
		acct := drv.Account(context.Background())
		if acct.CLIInstalled {
			t.Fatalf("CLIInstalled = true, want false when devicefarm-connect is missing")
		}
		if !strings.Contains(acct.CLIUpgrade, "devicefarm-connect") {
			t.Fatalf("CLIUpgrade = %q, want mention of devicefarm-connect", acct.CLIUpgrade)
		}
		if !acct.SignedIn || acct.Email != "alice@example.com" || acct.Org != "123456789012" {
			t.Fatalf("unexpected account identity: %+v", acct)
		}
		if !reflect.DeepEqual(acct.Scopes, []string{testProjectARN}) {
			t.Fatalf("Scopes = %v, want [%s]", acct.Scopes, testProjectARN)
		}
	})

	t.Run("signed in with env profile precedence", func(t *testing.T) {
		cs, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "creds.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.Set(ProviderID, cloud.Credentials{Profile: "stored-prof", Scope: testProjectARN2}); err != nil {
			t.Fatal(err)
		}
		var calls []cliCall
		drv := NewDriver(Config{
			Creds:       cs,
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv: func(k string) string {
				if k == "AWS_PROFILE" {
					return "env-prof"
				}
				return ""
			},
			RunCLI: func(_ context.Context, bin string, args []string, env []string) (string, string, error) {
				calls = append(calls, cliCall{bin: bin, args: append([]string(nil), args...), env: env})
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "sts get-caller-identity"):
					return `{"UserId":"AIDA123","Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/bob"}`, "", nil
				case strings.Contains(joined, "--next-token"):
					return "", "aws: error: unrecognized arguments: --next-token", errors.New("exit status 252")
				case strings.Contains(joined, "list-projects"):
					// aws CLI v2 paginates internally: one call returns every page.
					return fmt.Sprintf(`{"projects":[{"arn":%q,"name":"P1"},{"arn":%q,"name":"P2"}]}`, testProjectARN, testProjectARN2), "", nil
				default:
					return "", "unexpected args: " + joined, errors.New("unexpected")
				}
			},
		})
		acct := drv.Account(context.Background())
		if !acct.CLIInstalled || acct.CLIUpgrade != "" {
			t.Fatalf("CLIInstalled=%v CLIUpgrade=%q", acct.CLIInstalled, acct.CLIUpgrade)
		}
		if !acct.SignedIn || acct.Email != "bob" || acct.Org != "123456789012" || acct.AuthMethod != "env" {
			t.Fatalf("acct = %+v", acct)
		}
		// Stored default scope (testProjectARN2) is prioritized first.
		if !reflect.DeepEqual(acct.Scopes, []string{testProjectARN2, testProjectARN}) {
			t.Fatalf("Scopes = %v", acct.Scopes)
		}
		if len(calls) != 2 {
			t.Fatalf("got %d calls, want 2 (get-caller-identity + one auto-paginated list-projects)", len(calls))
		}
		for _, c := range calls {
			if len(c.args) < 2 || c.args[0] != "--profile" || c.args[1] != "env-prof" {
				t.Fatalf("expected --profile env-prof in call %v", c.args)
			}
		}
	})

	t.Run("sts failure reports signed out and skips list-projects", func(t *testing.T) {
		var calls int
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv:      emptyEnv,
			RunCLI: func(_ context.Context, _ string, _ []string, _ []string) (string, string, error) {
				calls++
				return "", "An error occurred (ExpiredToken) when calling the GetCallerIdentity operation: The security token included in the request is expired", errors.New("exit status 254")
			},
		})
		acct := drv.Account(context.Background())
		if acct.SignedIn {
			t.Fatalf("SignedIn = true, want false")
		}
		if !strings.Contains(acct.LoginError, "ExpiredToken") {
			t.Fatalf("LoginError = %q, want ExpiredToken", acct.LoginError)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	})

	t.Run("invalid env profile rejected before calling CLI", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv: func(k string) string {
				if k == "AWS_PROFILE" {
					return "--evil-flag"
				}
				return ""
			},
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})
		acct := drv.Account(context.Background())
		if called {
			t.Fatalf("CLI must not be invoked with invalid profile")
		}
		if acct.SignedIn || !strings.Contains(acct.LoginError, "invalid AWS profile") {
			t.Fatalf("acct = %+v", acct)
		}
	})
}

func TestSignInAndSignOut(t *testing.T) {
	credPath := filepath.Join(t.TempDir(), "cloud-credentials.json")
	cs, err := cloud.NewCredStore(credPath)
	if err != nil {
		t.Fatal(err)
	}

	var seenProfiles []string
	drv := NewDriver(Config{
		Creds:       cs,
		FindAWS:     fakeFinder("/fake/aws"),
		FindConnect: fakeFinder("/fake/devicefarm-connect"),
		Getenv:      emptyEnv,
		RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
			prof := ""
			if len(args) >= 2 && args[0] == "--profile" {
				prof = args[1]
			}
			seenProfiles = append(seenProfiles, prof)
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "sts get-caller-identity") {
				return `{"UserId":"U1","Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/dev"}`, "", nil
			}
			return fmt.Sprintf(`{"projects":[{"arn":%q}]}`, testProjectARN), "", nil
		},
	})

	// Reject raw secret fields.
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{APIKey: "AKIASECRET"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(APIKey) err = %v, want ErrBadRequest", err)
	}
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{AccessKey: "secret"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(AccessKey) err = %v, want ErrBadRequest", err)
	}
	// Reject invalid profile / scope / region.
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{Profile: "-bad"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(bad profile) err = %v, want ErrBadRequest", err)
	}
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{Scope: "not-an-arn"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(bad scope) err = %v, want ErrBadRequest", err)
	}
	if _, _, err := drv.SignIn(context.Background(), cloud.SignInRequest{Region: "BAD_REGION"}); !errors.Is(err, cloud.ErrBadRequest) {
		t.Fatalf("SignIn(bad region) err = %v, want ErrBadRequest", err)
	}

	// Valid SignIn persists profile + default scope.
	status, acct, err := drv.SignIn(context.Background(), cloud.SignInRequest{
		Profile: "mobile-qa",
		Scope:   testProjectARN,
	})
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if status != http.StatusOK || !acct.SignedIn || acct.AuthMethod != "stored" {
		t.Fatalf("SignIn result status=%d acct=%+v", status, acct)
	}
	stored, ok := cs.Get(ProviderID)
	if !ok || stored.Profile != "mobile-qa" || stored.Scope != testProjectARN || stored.Region != "us-west-2" {
		t.Fatalf("stored = %+v (ok=%v)", stored, ok)
	}
	if stored.APIKey != "" || stored.AccessKey != "" {
		t.Fatalf("no secrets should be stored: %+v", stored)
	}

	// SignOut clears CredStore.
	seenProfiles = nil
	acct2, err := drv.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatalf("expected stored config deleted after SignOut")
	}
	if acct2.AuthMethod != "cli" {
		t.Fatalf("AuthMethod after SignOut = %q, want cli", acct2.AuthMethod)
	}
	for _, p := range seenProfiles {
		if p != "" {
			t.Fatalf("expected no --profile after SignOut, got %q", p)
		}
	}
}

func TestCatalog(t *testing.T) {
	t.Run("filters android remote-access devices in one auto-paginated call", func(t *testing.T) {
		var calls []cliCall
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv:      emptyEnv,
			RunCLI: func(_ context.Context, bin string, args []string, _ []string) (string, string, error) {
				calls = append(calls, cliCall{bin: bin, args: append([]string(nil), args...)})
				if strings.Contains(strings.Join(args, " "), "--next-token") {
					return "", "aws: error: unrecognized arguments: --next-token", errors.New("exit status 252")
				}
				return fmt.Sprintf(`{
					"devices": [
						{"arn":%q,"name":"Google Pixel 8","platform":"ANDROID","os":"14","formFactor":"PHONE","remoteAccessEnabled":true,"availability":"HIGHLY_AVAILABLE"},
						{"arn":"arn:aws:devicefarm:us-west-2::device:IOS111","name":"iPhone 15","platform":"IOS","os":"17.4","formFactor":"PHONE","remoteAccessEnabled":true,"availability":"AVAILABLE"},
						{"arn":"arn:aws:devicefarm:us-west-2::device:NOREMOTE","name":"Old Android","platform":"ANDROID","os":"11","formFactor":"PHONE","remoteAccessEnabled":false,"availability":"AVAILABLE"},
						{"arn":%q,"name":"Samsung Galaxy Tab S9","platform":"ANDROID","os":"14","formFactor":"TABLET","remoteAccessEnabled":true,"availability":"BUSY"}
					]
				}`, testDeviceARN, testDeviceARN2), "", nil
			},
		})

		cat, err := drv.Catalog(context.Background(), testProjectARN)
		if err != nil {
			t.Fatalf("Catalog: %v", err)
		}
		if len(cat.Models) != 2 {
			t.Fatalf("got %d models (%+v), want 2", len(cat.Models), cat.Models)
		}
		if cat.Models[0].ID != testDeviceARN || cat.Models[0].Model != "Google Pixel 8" || cat.Models[0].Platform != "android" || cat.Models[0].OSVersion != "14" || cat.Models[0].Form != "phone" || !cat.Models[0].RealDevice || !cat.Models[0].Available {
			t.Fatalf("model[0] = %+v", cat.Models[0])
		}
		if cat.Models[1].ID != testDeviceARN2 || cat.Models[1].Form != "tablet" || !cat.Models[1].RealDevice || cat.Models[1].Available {
			t.Fatalf("model[1] = %+v", cat.Models[1])
		}
		if len(cat.Platforms["android"]) != 2 {
			t.Fatalf("Platforms[android] = %+v", cat.Platforms["android"])
		}
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1: aws CLI v2 has no --next-token and paginates itself", len(calls))
		}
		wantFirst := []string{"devicefarm", "list-devices", "--region", "us-west-2", "--output", "json", "--arn", testProjectARN}
		if !reflect.DeepEqual(calls[0].args, wantFirst) {
			t.Fatalf("first args = %v, want %v", calls[0].args, wantFirst)
		}
	})

	t.Run("rejects invalid scope ARN", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})
		if _, err := drv.Catalog(context.Background(), "not-a-valid-arn"); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("err = %v, want ErrBadRequest", err)
		}
		if called {
			t.Fatalf("CLI must not be called for invalid scope ARN")
		}
	})

	t.Run("missing aws CLI returns ErrNotInstalled", func(t *testing.T) {
		drv := NewDriver(Config{FindAWS: fakeFinder(""), Getenv: emptyEnv})
		if _, err := drv.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotInstalled) {
			t.Fatalf("err = %v, want ErrNotInstalled", err)
		}
	})

	t.Run("expired credentials return ErrNotSignedIn", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				return "", "Unable to locate credentials. You can configure credentials by running \"aws configure\".", errors.New("exit 253")
			},
		})
		if _, err := drv.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrNotSignedIn) {
			t.Fatalf("err = %v, want ErrNotSignedIn", err)
		}
	})

	t.Run("invalid JSON returns ErrUpstream", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				return "{broken", "", nil
			},
		})
		if _, err := drv.Catalog(context.Background(), ""); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
	})
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestReserveErrorsAndCancellation(t *testing.T) {
	t.Run("rejects invalid ARNs before invoking CLI", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv:      emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})

		cases := []cloud.StartRequest{
			{Scope: "", DeviceID: testDeviceARN},
			{Scope: "bad-project", DeviceID: testDeviceARN},
			{Scope: testProjectARN, DeviceID: ""},
			{Scope: testProjectARN, DeviceID: "bad-device"},
			{Scope: testProjectARN, DeviceID: testProjectARN}, // project ARN where device ARN expected
		}
		for _, req := range cases {
			if _, err := drv.Reserve(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
				t.Errorf("Reserve(%+v) err = %v, want ErrBadRequest", req, err)
			}
		}
		if called {
			t.Fatalf("CLI must never be called for invalid ARNs")
		}
	})

	t.Run("fails fast when devicefarm-connect is missing", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder(""),
			Getenv:      emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})
		_, err := drv.Reserve(context.Background(), cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
		if !errors.Is(err, cloud.ErrNotInstalled) {
			t.Fatalf("err = %v, want ErrNotInstalled", err)
		}
		if called {
			t.Fatalf("must not create billed session when devicefarm-connect is missing")
		}
	})

	t.Run("uses stored default scope when req.Scope is empty", func(t *testing.T) {
		cs, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "creds.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.Set(ProviderID, cloud.Credentials{Scope: testProjectARN}); err != nil {
			t.Fatal(err)
		}
		drv := NewDriver(Config{
			Creds:        cs,
			FindAWS:      fakeFinder("/fake/aws"),
			FindConnect:  fakeFinder("/fake/devicefarm-connect"),
			Getenv:       emptyEnv,
			PollInterval: time.Millisecond,
			RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"RUNNING"}}`, testSessionARN), "", nil
			},
		})
		res, err := drv.Reserve(context.Background(), cloud.StartRequest{DeviceID: testDeviceARN, Model: "Pixel 8", OSVersion: "14"})
		if err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if res.Scope != testProjectARN || res.SessionID != testSessionARN || res.Model != "Pixel 8" {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("terminal session failure during polling returns ErrUpstream", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS:      fakeFinder("/fake/aws"),
			FindConnect:  fakeFinder("/fake/devicefarm-connect"),
			Getenv:       emptyEnv,
			PollInterval: time.Millisecond,
			RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "create-remote-access-session") {
					return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING"}}`, testSessionARN), "", nil
				}
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"COMPLETED","result":"ERRORED","message":"device unavailable"}}`, testSessionARN), "", nil
			},
		})
		_, err := drv.Reserve(context.Background(), cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
		if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "device unavailable") {
			t.Fatalf("err = %v, want ErrUpstream with 'device unavailable'", err)
		}
	})

	t.Run("cancellation during polling stops leaked session", func(t *testing.T) {
		var stopped atomic.Bool
		ctx, cancel := context.WithCancel(context.Background())
		drv := NewDriver(Config{
			FindAWS:      fakeFinder("/fake/aws"),
			FindConnect:  fakeFinder("/fake/devicefarm-connect"),
			Getenv:       emptyEnv,
			PollInterval: 50 * time.Millisecond,
			RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "create-remote-access-session"):
					cancel()
					return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING"}}`, testSessionARN), "", nil
				case strings.Contains(joined, "stop-remote-access-session"):
					stopped.Store(true)
					return `{}`, "", nil
				default:
					return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING"}}`, testSessionARN), "", nil
				}
			},
		})
		_, err := drv.Reserve(ctx, cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !stopped.Load() {
			t.Fatalf("expected best-effort stop-remote-access-session on cancellation")
		}
	})

	t.Run("records the ARN before polling and keeps it on poll failure", func(t *testing.T) {
		var recorded []string
		ctx := cloud.WithReservationRecorder(context.Background(), func(res cloud.TunnelReservation) error {
			recorded = append(recorded, res.SessionID)
			return nil
		})
		for name, poll := range map[string]func() (string, string, error){
			"cli error": func() (string, string, error) {
				return "", "Authorization: Bearer tok_abcdef123456", errors.New("exit 255")
			},
			"malformed": func() (string, string, error) { return "{not json", "", nil },
			"different arn": func() (string, string, error) {
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"RUNNING"}}`, testSessionARN+"x"), "", nil
			},
			"terminal state": func() (string, string, error) { return `{"remoteAccessSession":{"status":"STOPPING"}}`, "", nil },
		} {
			recorded = nil
			drv := NewDriver(Config{
				FindAWS:      fakeFinder("/fake/aws"),
				FindConnect:  fakeFinder("/fake/devicefarm-connect"),
				Getenv:       emptyEnv,
				PollInterval: time.Millisecond,
				RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
					joined := strings.Join(args, " ")
					switch {
					case strings.Contains(joined, "create-remote-access-session"):
						return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING"}}`, testSessionARN), "", nil
					case strings.Contains(joined, "get-remote-access-session"):
						return poll()
					}
					return `{}`, "", nil
				},
			})
			res, err := drv.Reserve(ctx, cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
			if err == nil || res.SessionID != testSessionARN {
				t.Fatalf("%s: Reserve = (%q, %v), want the created ARN and an error", name, res.SessionID, err)
			}
			if strings.Contains(err.Error(), "tok_abcdef123456") {
				t.Fatalf("%s: error leaks a token: %v", name, err)
			}
			if len(recorded) != 1 || recorded[0] != testSessionARN {
				t.Fatalf("%s: recorded = %v", name, recorded)
			}
		}
	})
}

func TestPreflight(t *testing.T) {
	newDrv := func(aws, dc string) (*Driver, *bool) {
		called := new(bool)
		return NewDriver(Config{
			FindAWS:     fakeFinder(aws),
			FindConnect: fakeFinder(dc),
			Getenv:      emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				*called = true
				return "", "", nil
			},
		}), called
	}
	var _ cloud.ADBTunnelPreflight = (*Driver)(nil)

	t.Run("accepts android and an empty platform", func(t *testing.T) {
		drv, called := newDrv("/fake/aws", "/fake/devicefarm-connect")
		for _, plat := range []string{"", "android", "Android"} {
			if err := drv.Preflight(context.Background(), cloud.StartRequest{Platform: plat, Scope: testProjectARN, DeviceID: testDeviceARN}); err != nil {
				t.Errorf("platform %q: %v", plat, err)
			}
		}
		if *called {
			t.Fatal("Preflight must not run the CLI")
		}
	})

	t.Run("rejects other platforms with ErrBadRequest", func(t *testing.T) {
		drv, _ := newDrv("/fake/aws", "/fake/devicefarm-connect")
		for _, plat := range []string{"ios", "iOS", "web"} {
			err := drv.Preflight(context.Background(), cloud.StartRequest{Platform: plat, Scope: testProjectARN, DeviceID: testDeviceARN})
			if !errors.Is(err, cloud.ErrBadRequest) {
				t.Errorf("platform %q: err = %v, want ErrBadRequest", plat, err)
			}
		}
	})

	t.Run("rejects bad ARNs with ErrBadRequest", func(t *testing.T) {
		drv, _ := newDrv("/fake/aws", "/fake/devicefarm-connect")
		for _, req := range []cloud.StartRequest{
			{DeviceID: testDeviceARN},
			{Scope: "bad-project", DeviceID: testDeviceARN},
			{Scope: testProjectARN},
			{Scope: testProjectARN, DeviceID: "bad-device"},
			{Scope: testProjectARN, DeviceID: testProjectARN},
		} {
			if err := drv.Preflight(context.Background(), req); !errors.Is(err, cloud.ErrBadRequest) {
				t.Errorf("%+v: err = %v, want ErrBadRequest", req, err)
			}
		}
	})

	t.Run("missing binaries are ErrNotInstalled", func(t *testing.T) {
		req := cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN}
		for name, c := range map[string][2]string{
			"no aws":                {"", "/fake/devicefarm-connect"},
			"no devicefarm-connect": {"/fake/aws", ""},
			"neither":               {"", ""},
		} {
			drv, _ := newDrv(c[0], c[1])
			if err := drv.Preflight(context.Background(), req); !errors.Is(err, cloud.ErrNotInstalled) {
				t.Errorf("%s: err = %v, want ErrNotInstalled", name, err)
			}
		}
	})

	t.Run("manager Start returns the preflight error and reserves nothing", func(t *testing.T) {
		var calls atomic.Int32
		mgr, err := NewProvider(Config{
			StatePath:   filepath.Join(t.TempDir(), "aws.json"),
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/devicefarm-connect"),
			Getenv:      emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				calls.Add(1)
				return "", "", nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = mgr.Start(context.Background(), cloud.StartRequest{Platform: "ios", Scope: testProjectARN, DeviceID: testDeviceARN})
		if !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("Start(ios) err = %v, want ErrBadRequest", err)
		}
		if sess, _ := mgr.Sessions(context.Background(), false); len(sess) != 0 {
			t.Fatalf("sessions = %+v, want none", sess)
		}
		if calls.Load() != 0 {
			t.Fatalf("CLI ran %d times", calls.Load())
		}
	})
}

func TestReserveKeepsARNWhenOptionalFieldsDoNotDecode(t *testing.T) {
	var recorded []cloud.TunnelReservation
	ctx := cloud.WithReservationRecorder(context.Background(), func(res cloud.TunnelReservation) error {
		recorded = append(recorded, res)
		return nil
	})
	var stops atomic.Int32
	drv := NewDriver(Config{
		FindAWS:     fakeFinder("/fake/aws"),
		FindConnect: fakeFinder("/fake/devicefarm-connect"),
		Getenv:      emptyEnv,
		RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "create-remote-access-session"):
				// device is a string, not an object: the full decode fails.
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING","device":"oops"}}`, testSessionARN), "", nil
			case strings.Contains(joined, "stop-remote-access-session"):
				stops.Add(1)
			}
			return `{}`, "", nil
		},
	})
	res, err := drv.Reserve(ctx, cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
	if !errors.Is(err, cloud.ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream", err)
	}
	if res.SessionID != testSessionARN {
		t.Fatalf("returned SessionID = %q, want the billed ARN", res.SessionID)
	}
	if len(recorded) != 1 || recorded[0].SessionID != testSessionARN {
		t.Fatalf("recorded = %+v, want the ARN recorded once", recorded)
	}
	if stops.Load() != 1 {
		t.Fatalf("stop calls = %d, want 1", stops.Load())
	}
}

func TestReleaseUsesTheARNRegion(t *testing.T) {
	const eastARN = "arn:aws:devicefarm:eu-central-1:123456789012:session:070fc3ca-7ec1-4741-9c1f-d3e044efc506/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	var got []cliCall
	drv := NewDriver(Config{
		FindAWS:     fakeFinder("/fake/aws"),
		FindConnect: fakeFinder(""),
		Getenv: func(k string) string {
			if k == "AWS_REGION" {
				return "us-east-1" // the region configured now differs from the session's
			}
			return ""
		},
		RunCLI: func(_ context.Context, bin string, args []string, env []string) (string, string, error) {
			got = append(got, cliCall{bin, args, env})
			return `{}`, "", nil
		},
	})
	if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: eastARN}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("calls = %d", len(got))
	}
	args := strings.Join(got[0].args, " ")
	if !strings.Contains(args, "--region eu-central-1") || strings.Contains(args, "us-east-1") {
		t.Fatalf("release args = %q, want the ARN's region", args)
	}
	if !strings.Contains(args, "--arn "+eastARN) {
		t.Fatalf("release args = %q", args)
	}

	// A bad region configured now must not block releasing a billed session.
	drv = NewDriver(Config{
		FindAWS: fakeFinder("/fake/aws"),
		Getenv: func(k string) string {
			if k == "AWS_REGION" {
				return "not a region"
			}
			return ""
		},
		RunCLI: func(context.Context, string, []string, []string) (string, string, error) { return `{}`, "", nil },
	})
	if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: eastARN}); err != nil {
		t.Fatalf("Release with a bad configured region: %v", err)
	}
}

func TestRegionFromARN(t *testing.T) {
	for in, want := range map[string]string{
		testSessionARN: "us-west-2",
		"arn:aws:devicefarm:eu-central-1:123456789012:session:p/s": "eu-central-1",
		"":                                    "",
		"arn:aws:s3:us-west-2:123456789012:x": "",
		"not an arn":                          "",
	} {
		if got := regionFromARN(in); got != want {
			t.Errorf("regionFromARN(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Strict fake of the two CLIs.
//
// The grammar mirrors `devicefarm-connect` v1.0.0 --help and the aws CLI v2
// help pages: an unknown subcommand or flag fails the way the real parsers do,
// so a driver speaking the old `device-connect --session-arn ... --region ...
// --endpoint ...` dialect or `--next-token` pagination cannot pass.
// ---------------------------------------------------------------------------

const (
	fakeAWSBin = "/fake/aws"
	fakeDCBin  = "/fake/devicefarm-connect"
)

type fakeDevice struct {
	name   string
	serial string
	arn    string
}

type bridgeFake struct {
	mu       sync.Mutex
	calls    []cliCall
	bridgeUp bool
	devices  []fakeDevice

	// add behaviour
	addStdout    string // "" = the real listening line
	addStderr    string
	addFail      bool
	serialOf     func(arn string) string
	listJSON     func(devs []fakeDevice) string // nil = the README shape
	listHidden   int                            // number of `device list` calls that return no devices yet
	listCalls    int
	removeStderr string // when set, `device remove` fails with it
	stopStderr   string // when set, `bridge stop` fails with it
	awsStops     []cliCall
	sessionPoll  int

	// bridge status behaviour: statusOut overrides the output (nil = the real
	// {"running":bool,"devices":[...]} shape), statusStderr fails the call.
	statusOut    *string
	statusStderr string
	statusCalls  int
}

func (f *bridgeFake) record(bin string, args, env []string) {
	f.calls = append(f.calls, cliCall{bin: bin, args: append([]string(nil), args...), env: append([]string(nil), env...)})
}

func (f *bridgeFake) run(_ context.Context, bin string, args []string, env []string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(bin, args, env)
	switch bin {
	case fakeAWSBin:
		return f.runAWS(args, env)
	case fakeDCBin:
		return f.runDC(args, env)
	}
	return "", "unknown binary " + bin, errors.New("exit status 127")
}

func usageErr(prog, msg string) (string, string, error) {
	return "", fmt.Sprintf("usage: %s ...\n%s: error: %s", prog, prog, msg), errors.New("exit status 2")
}

// runDC implements: device add --session-arn ARN | device list [--json] |
// device remove [--session-arn ARN] | bridge start | bridge status [--json] |
// bridge stop. Global --debug is accepted.
func (f *bridgeFake) runDC(args, env []string) (string, string, error) {
	const prog = "devicefarm-connect"
	var rest []string
	for _, a := range args {
		if a == "--debug" {
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) < 2 {
		return usageErr(prog, "the following arguments are required: command")
	}
	group, cmd, flags := rest[0], rest[1], rest[2:]

	// parseFlags accepts only the named flags; value flags consume one value.
	parseFlags := func(boolFlags, valueFlags []string) (map[string]string, error) {
		got := map[string]string{}
		for i := 0; i < len(flags); i++ {
			a := flags[i]
			switch {
			case contains(boolFlags, a):
				got[a] = "true"
			case contains(valueFlags, a):
				if i+1 >= len(flags) {
					return nil, fmt.Errorf("argument %s: expected one argument", a)
				}
				i++
				got[a] = flags[i]
			default:
				return nil, fmt.Errorf("unrecognized arguments: %s", a)
			}
		}
		return got, nil
	}
	bad := func(err error) (string, string, error) { return usageErr(prog, err.Error()) }

	switch group + " " + cmd {
	case "device add":
		fl, err := parseFlags(nil, []string{"--session-arn"})
		if err != nil {
			return bad(err)
		}
		arn, ok := fl["--session-arn"]
		if !ok {
			return usageErr(prog, "the following arguments are required: --session-arn")
		}
		if f.addFail {
			return "", f.addStderr, errors.New("exit status 1")
		}
		f.bridgeUp = true
		serial := "12345DFDEVICE"
		if f.serialOf != nil {
			serial = f.serialOf(arn)
		}
		f.devices = append(f.devices, fakeDevice{name: "Google Pixel 8", serial: serial, arn: arn})
		if f.addStdout != "" {
			return f.addStdout, "", nil
		}
		return "devicefarm-connect listening on port 5037 with connected device: Google Pixel 8\n", "", nil
	case "device list":
		if _, err := parseFlags([]string{"--json"}, nil); err != nil {
			return bad(err)
		}
		f.bridgeUp = true // `device list` starts a bridge when none runs
		f.listCalls++
		devs := f.devices
		if f.listCalls <= f.listHidden {
			devs = nil
		}
		if f.listJSON != nil {
			return f.listJSON(devs), "", nil
		}
		return listREADME(devs), "", nil
	case "device remove":
		fl, err := parseFlags(nil, []string{"--session-arn"})
		if err != nil {
			return bad(err)
		}
		// A failure that is not "bridge is not running" (a timeout, a
		// crash) happens whether or not a bridge runs.
		if f.removeStderr != "" {
			return "", f.removeStderr, errors.New("exit status 1")
		}
		if !f.bridgeUp {
			return "", "devicefarm-connect: error: bridge is not running\ncause: no bridge process found\nfix: run `devicefarm-connect bridge start`", errors.New("exit status 1")
		}
		if arn, ok := fl["--session-arn"]; ok {
			kept := f.devices[:0:0]
			for _, d := range f.devices {
				if d.arn != arn {
					kept = append(kept, d)
				}
			}
			f.devices = kept
		} else {
			f.devices = nil
		}
		return "", "", nil
	case "bridge start":
		if _, err := parseFlags(nil, nil); err != nil {
			return bad(err)
		}
		f.bridgeUp = true
		return "devicefarm-connect listening on port 5037\n", "", nil
	case "bridge status":
		if _, err := parseFlags([]string{"--json"}, nil); err != nil {
			return bad(err)
		}
		// Observed against devicefarm-connect v1.0.0: with no bridge this prints
		// {"running":false,"devices":[]} and exits 0. It never starts one.
		f.statusCalls++
		if f.statusStderr != "" {
			return "", f.statusStderr, errors.New("exit status 1")
		}
		if f.statusOut != nil {
			return *f.statusOut, "", nil
		}
		return fmt.Sprintf(`{"running":%t,"devices":%s}`, f.bridgeUp, strings.TrimSuffix(strings.TrimPrefix(listREADME(f.devices), `{"devices":`), "}\n")) + "\n", "", nil
	case "bridge stop":
		if _, err := parseFlags(nil, nil); err != nil {
			return bad(err)
		}
		if f.stopStderr != "" {
			return "", f.stopStderr, errors.New("exit status 1")
		}
		if !f.bridgeUp {
			return "", "devicefarm-connect: error: bridge is not running", errors.New("exit status 1")
		}
		f.bridgeUp = false
		f.devices = nil
		return "", "", nil
	}
	return usageErr(prog, fmt.Sprintf("invalid choice: %q", group+" "+cmd))
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func listREADME(devs []fakeDevice) string {
	var rows []string
	for _, d := range devs {
		rows = append(rows, fmt.Sprintf(`{"name":%q,"serial":%q,"sessionArn":%q}`, d.name, d.serial, d.arn))
	}
	return `{"devices":[` + strings.Join(rows, ",") + `]}` + "\n"
}

// runAWS accepts the aws CLI v2 flags this driver may use. aws CLI v2 has no
// --next-token on list-devices / list-projects (it paginates itself).
func (f *bridgeFake) runAWS(args, env []string) (string, string, error) {
	full := args
	if len(args) >= 2 && args[0] == "--profile" {
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "sts" && args[1] == "get-caller-identity" {
		return `{"UserId":"U1","Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/dev"}`, "", nil
	}
	if len(args) < 2 || args[0] != "devicefarm" {
		return "", "aws: error: argument command: Invalid choice", errors.New("exit status 252")
	}
	allowed := map[string][]string{
		"list-projects":                {"--region", "--output"},
		"list-devices":                 {"--region", "--output", "--arn"},
		"create-remote-access-session": {"--region", "--output", "--project-arn", "--device-arn", "--interaction-mode"},
		"get-remote-access-session":    {"--region", "--output", "--arn"},
		"stop-remote-access-session":   {"--region", "--output", "--arn"},
	}
	flags, ok := allowed[args[1]]
	if !ok {
		return "", "aws: error: argument operation: Invalid choice", errors.New("exit status 252")
	}
	for i := 2; i < len(args); i += 2 {
		if !contains(flags, args[i]) || i+1 >= len(args) {
			return "", "\nusage: aws [options] <command> <subcommand> [<subcommand> ...] [parameters]\naws: error: Unknown options: " + args[i], errors.New("exit status 252")
		}
	}
	switch args[1] {
	case "list-projects":
		return fmt.Sprintf(`{"projects":[{"arn":%q,"name":"P"}]}`, testProjectARN), "", nil
	case "create-remote-access-session":
		return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PENDING","device":{"arn":%q,"name":"Google Pixel 8","os":"14"}}}`, testSessionARN, testDeviceARN), "", nil
	case "get-remote-access-session":
		f.sessionPoll++
		if f.sessionPoll == 1 {
			return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PREPARING"}}`, testSessionARN), "", nil
		}
		return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"RUNNING","device":{"arn":%q,"name":"Google Pixel 8","os":"14"}}}`, testSessionARN, testDeviceARN), "", nil
	case "stop-remote-access-session":
		f.awsStops = append(f.awsStops, cliCall{bin: fakeAWSBin, args: append([]string(nil), full...), env: env})
		return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"STOPPING"}}`, testSessionARN), "", nil
	}
	return `{}`, "", nil
}

// snapshot returns the recorded calls.
func (f *bridgeFake) snapshot() []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cliCall(nil), f.calls...)
}

// dcCalls returns the devicefarm-connect calls as "device add --session-arn X" strings.
func (f *bridgeFake) dcCalls() []string {
	var out []string
	for _, c := range f.snapshot() {
		if c.bin == fakeDCBin {
			out = append(out, strings.Join(c.args, " "))
		}
	}
	return out
}

func (f *bridgeFake) count(prefix string) int {
	n := 0
	for _, c := range f.dcCalls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *bridgeFake) state() (up bool, devs []fakeDevice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bridgeUp, append([]fakeDevice(nil), f.devices...)
}

func (f *bridgeFake) driver(extra ...func(*Config)) *Driver {
	cfg := Config{
		FindAWS:        fakeFinder(fakeAWSBin),
		FindConnect:    fakeFinder(fakeDCBin),
		Getenv:         emptyEnv,
		RunCLI:         f.run,
		PollInterval:   time.Millisecond,
		ConnectTimeout: 300 * time.Millisecond,
	}
	for _, fn := range extra {
		fn(&cfg)
	}
	return NewDriver(cfg)
}

func envHas(env []string, kv string) bool { return contains(env, kv) }
func envKeyPresent(env []string, key string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, key+"=") {
			return true
		}
	}
	return false
}

// The fake itself must reject the dialects the old driver spoke, otherwise the
// tests below prove nothing.
func TestFakeCLIRejectsTheOldDialect(t *testing.T) {
	f := &bridgeFake{}
	ctx := context.Background()
	for name, args := range map[string][]string{
		"no subcommand":      {"--session-arn", testSessionARN},
		"region flag":        {"device", "add", "--session-arn", testSessionARN, "--region", "us-west-2"},
		"endpoint flag":      {"device", "add", "--session-arn", testSessionARN, "--endpoint", "wss://x"},
		"profile flag":       {"device", "add", "--session-arn", testSessionARN, "--profile", "p"},
		"add without ARN":    {"device", "add"},
		"unknown subcommand": {"device", "attach"},
	} {
		if _, _, err := f.run(ctx, fakeDCBin, args, nil); err == nil {
			t.Errorf("%s: fake accepted %v", name, args)
		}
	}
	if _, _, err := f.run(ctx, fakeAWSBin, []string{"devicefarm", "list-devices", "--region", "us-west-2", "--next-token", "x"}, nil); err == nil {
		t.Error("fake aws accepted --next-token")
	}
}

func TestFullLifecycleViaADBTunnelManager(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "aws-state.json")
	f := &bridgeFake{}
	var mu sync.Mutex
	var endedTargets []string

	mgr, err := NewProvider(Config{
		StatePath:      statePath,
		FindAWS:        fakeFinder(fakeAWSBin),
		FindConnect:    fakeFinder(fakeDCBin),
		Getenv:         emptyEnv,
		PollInterval:   time.Millisecond,
		ConnectTimeout: time.Second,
		Presence:       func(string) string { return "device" },
		EndTarget: func(id, reason string) {
			mu.Lock()
			endedTargets = append(endedTargets, id+":"+reason)
			mu.Unlock()
		},
		RunCLI: f.run,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := mgr.Start(context.Background(), cloud.StartRequest{Platform: "android", DeviceID: testDeviceARN, Scope: testProjectARN})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "session active", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})
	ss, _ := mgr.Sessions(context.Background(), false)
	s := ss[0]
	if s.Provider != "aws" || s.SessionID != testSessionARN || s.Target != "12345DFDEVICE" || s.Model != "Google Pixel 8" || s.OSVersion != "14" || s.Scope != testProjectARN {
		t.Fatalf("active session = %+v", s)
	}
	decs := mgr.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "12345DFDEVICE" || decs[0].Info.SessionID != testSessionARN {
		t.Fatalf("Decorations = %+v", decs)
	}

	// The reservation persists the region and the profile that created it.
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var saved []struct {
		Res cloud.TunnelReservation `json:"res"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil || len(saved) != 1 {
		t.Fatalf("saved state = %s (err=%v)", raw, err)
	}
	if p, ok := saved[0].Res.Metadata["profile"]; !ok || p != "" {
		t.Fatalf("saved metadata = %v, want an explicit empty profile", saved[0].Res.Metadata)
	}
	if saved[0].Res.Metadata["region"] != "us-west-2" || saved[0].Res.DeviceKind != "device" {
		t.Fatalf("saved reservation = %+v", saved[0].Res)
	}

	// create-remote-access-session is NO_VIDEO; no profile flag without a profile.
	calls := f.snapshot()
	wantCreate := []string{
		"devicefarm", "create-remote-access-session",
		"--region", "us-west-2",
		"--project-arn", testProjectARN,
		"--device-arn", testDeviceARN,
		"--interaction-mode", "NO_VIDEO",
		"--output", "json",
	}
	if !reflect.DeepEqual(calls[0].args, wantCreate) {
		t.Fatalf("create args = %v, want %v", calls[0].args, wantCreate)
	}
	// device add: subcommand grammar, region by environment only.
	var add *cliCall
	for i := range calls {
		if calls[i].bin == fakeDCBin && len(calls[i].args) > 1 && calls[i].args[1] == "add" {
			add = &calls[i]
		}
	}
	if add == nil {
		t.Fatalf("devicefarm-connect device add never ran: %v", f.dcCalls())
	}
	if want := []string{"device", "add", "--session-arn", testSessionARN}; !reflect.DeepEqual(add.args, want) {
		t.Fatalf("add args = %v, want %v", add.args, want)
	}
	if !envHas(add.env, "AWS_REGION=us-west-2") || envKeyPresent(add.env, "AWS_PROFILE") {
		t.Fatalf("add env = %v, want AWS_REGION only", add.env)
	}

	afterStop, err := mgr.Stop(context.Background(), resp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(afterStop) != 0 {
		t.Fatalf("sessions after Stop = %+v", afterStop)
	}

	f.mu.Lock()
	stops := append([]cliCall(nil), f.awsStops...)
	f.mu.Unlock()
	if len(stops) != 1 {
		t.Fatalf("stop-remote-access-session ran %d times, want 1", len(stops))
	}
	wantStop := []string{"devicefarm", "stop-remote-access-session", "--region", "us-west-2", "--arn", testSessionARN, "--output", "json"}
	if !reflect.DeepEqual(stops[0].args, wantStop) {
		t.Fatalf("stop args = %v, want %v", stops[0].args, wantStop)
	}
	// Local side: the device is removed by ARN and the emptied bridge stopped.
	if f.count("device remove --session-arn "+testSessionARN) < 1 {
		t.Fatalf("no device remove by session ARN: %v", f.dcCalls())
	}
	// Stop = Close (remove, list, bridge stop) then Release (remove finds the
	// bridge down and returns). A list after that would restart the bridge
	// and bounce loupe's adb server, so exactly one stop and a fixed sequence.
	wantDC := []string{
		"device add --session-arn " + testSessionARN,
		"device list --json",
		"device remove --session-arn " + testSessionARN,
		"device list --json",
		"bridge stop",
		"device remove --session-arn " + testSessionARN,
	}
	if got := f.dcCalls(); !reflect.DeepEqual(got, wantDC) {
		t.Fatalf("devicefarm-connect calls = %v\nwant %v", got, wantDC)
	}
	if up, devs := f.state(); up || len(devs) != 0 {
		t.Fatalf("bridge left running=%v devices=%v", up, devs)
	}
	mu.Lock()
	ended := append([]string(nil), endedTargets...)
	mu.Unlock()
	if !reflect.DeepEqual(ended, []string{"12345DFDEVICE:shutDown"}) {
		t.Fatalf("endedTargets = %v", ended)
	}
}

func TestConnect(t *testing.T) {
	res := cloud.TunnelReservation{SessionID: testSessionARN}

	t.Run("one-shot add then the serial from device list --json", func(t *testing.T) {
		f := &bridgeFake{}
		h, err := f.driver().Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		if h.Serial != "12345DFDEVICE" {
			t.Fatalf("Serial = %q, want 12345DFDEVICE (adb serial, not host:port)", h.Serial)
		}
		got := f.dcCalls()
		if len(got) < 2 || got[0] != "device add --session-arn "+testSessionARN || got[1] != "device list --json" {
			t.Fatalf("calls = %v", got)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		if up, devs := f.state(); up || len(devs) != 0 {
			t.Fatalf("after Close: up=%v devs=%v", up, devs)
		}
		// Close is idempotent: a second call finds nothing to detach.
		if err := h.Close(); err != nil {
			t.Fatalf("second Close = %v", err)
		}
	})

	t.Run("region and profile travel in the environment, never as flags", func(t *testing.T) {
		f := &bridgeFake{}
		r := res
		r.Metadata = map[string]string{"profile": "mobile-qa"}
		h, err := f.driver().Connect(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
		for _, c := range f.snapshot() {
			if c.bin != fakeDCBin {
				continue
			}
			if !envHas(c.env, "AWS_REGION=us-west-2") || !envHas(c.env, "AWS_PROFILE=mobile-qa") {
				t.Fatalf("%v env = %v, want AWS_REGION and AWS_PROFILE", c.args, c.env)
			}
		}
	})

	t.Run("matches the device by session ARN among several", func(t *testing.T) {
		f := &bridgeFake{
			bridgeUp: true,
			devices:  []fakeDevice{{name: "Other", serial: "OTHERSERIAL1", arn: testSessionARN + "-other"}},
			serialOf: func(string) string { return "12345DFDEVICE" },
		}
		h, err := f.driver().Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if h.Serial != "12345DFDEVICE" {
			t.Fatalf("Serial = %q, took another session's device", h.Serial)
		}
	})

	t.Run("sole device without a session ARN is ours", func(t *testing.T) {
		f := &bridgeFake{listJSON: func(devs []fakeDevice) string {
			if len(devs) == 0 {
				return `{"devices":[]}`
			}
			return `{"devices":[{"Name":"Google Pixel 8","Serial":"12345DFDEVICE"}]}`
		}}
		h, err := f.driver().Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if h.Serial != "12345DFDEVICE" {
			t.Fatalf("Serial = %q", h.Serial)
		}
	})

	t.Run("tolerates key spelling and a banner line", func(t *testing.T) {
		f := &bridgeFake{listJSON: func(devs []fakeDevice) string {
			return "devicefarm-connect 1.0.0\n" + `{"devices":[{"device_name":"Pixel","adb_serial":"12345DFDEVICE","session_arn":"` + testSessionARN + `"}]}`
		}}
		h, err := f.driver().Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if h.Serial != "12345DFDEVICE" {
			t.Fatalf("Serial = %q", h.Serial)
		}
	})

	t.Run("waits for the device to show up in the list", func(t *testing.T) {
		f := &bridgeFake{listHidden: 3}
		h, err := f.driver().Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if f.count("device list --json") < 4 {
			t.Fatalf("polled %d times, want >= 4", f.count("device list --json"))
		}
	})

	t.Run("a device belonging to another session is never taken; add is rolled back", func(t *testing.T) {
		f := &bridgeFake{listJSON: func([]fakeDevice) string {
			return `{"devices":[{"serial":"SOMEONEELSE1","sessionArn":"` + testSessionARN + `-other"}]}`
		}}
		_, err := f.driver().Connect(context.Background(), res)
		if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v, want ErrUpstream timeout", err)
		}
		if f.count("device remove --session-arn "+testSessionARN) != 1 {
			t.Fatalf("a failed lookup must remove the added device by ARN: %v", f.dcCalls())
		}
	})

	t.Run("an unsafe serial is rejected", func(t *testing.T) {
		f := &bridgeFake{serialOf: func(string) string { return "-s evil" }}
		_, err := f.driver().Connect(context.Background(), res)
		if err == nil {
			t.Fatal("Connect accepted a serial that would parse as an adb flag")
		}
		if f.count("device remove --session-arn "+testSessionARN) != 1 {
			t.Fatalf("calls = %v", f.dcCalls())
		}
	})

	t.Run("context cancelled while waiting still removes the device", func(t *testing.T) {
		f := &bridgeFake{listHidden: 1 << 20}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			waitFor(t, "first list call", func() bool { return f.count("device list --json") >= 1 })
			cancel()
		}()
		_, err := f.driver(func(c *Config) { c.ConnectTimeout = 5 * time.Second }).Connect(ctx, res)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if f.count("device remove --session-arn "+testSessionARN) != 1 {
			t.Fatalf("calls = %v", f.dcCalls())
		}
	})

	t.Run("bridge on another port than loupe's adb is an error", func(t *testing.T) {
		f := &bridgeFake{addStdout: "devicefarm-connect listening on port 5040 with connected device: Pixel\n"}
		_, err := f.driver().Connect(context.Background(), res)
		if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "5040") || !strings.Contains(err.Error(), "5037") {
			t.Fatalf("err = %v, want a port mismatch naming 5040 and 5037", err)
		}
		if f.count("device remove --session-arn "+testSessionARN) != 1 {
			t.Fatalf("calls = %v", f.dcCalls())
		}
	})

	t.Run("a non-default ANDROID_ADB_SERVER_PORT that matches is accepted", func(t *testing.T) {
		f := &bridgeFake{addStdout: "devicefarm-connect listening on port 5040 with connected device: Pixel\n"}
		drv := f.driver(func(c *Config) {
			c.Getenv = func(k string) string {
				if k == "ANDROID_ADB_SERVER_PORT" {
					return "5040"
				}
				return ""
			}
		})
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
	})

	t.Run("device add failure: error, cause and fix are surfaced, nothing is left behind", func(t *testing.T) {
		f := &bridgeFake{
			addFail:   true,
			addStderr: "devicefarm-connect: error: session is not running\ncause: the remote access session has ended\nfix: start a new session",
		}
		_, err := f.driver().Connect(context.Background(), res)
		if !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		for _, want := range []string{"session is not running", "the remote access session has ended", "start a new session"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %q, missing %q", err, want)
			}
		}
		if up, _ := f.state(); up {
			t.Fatalf("bridge left running after a failed add: %v", f.dcCalls())
		}
	})

	t.Run("credential problems map to ErrNotSignedIn", func(t *testing.T) {
		f := &bridgeFake{addFail: true, addStderr: "devicefarm-connect: error: Unable to locate credentials\nfix: run aws configure"}
		_, err := f.driver().Connect(context.Background(), res)
		if !errors.Is(err, cloud.ErrNotSignedIn) {
			t.Fatalf("err = %v, want ErrNotSignedIn", err)
		}
	})

	t.Run("invalid ARN, invalid profile and a missing binary never run the CLI", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver()
		if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "bad"}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("bad ARN err = %v", err)
		}
		if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": "--evil"}}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("bad profile err = %v", err)
		}
		if _, err := f.driver(func(c *Config) { c.FindConnect = fakeFinder("") }).Connect(context.Background(), res); !errors.Is(err, cloud.ErrNotInstalled) {
			t.Fatalf("missing binary err = %v", err)
		}
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("CLI ran %d times", n)
		}
	})
}

// One bridge serves every attached device: releasing one session must leave
// the others attached, and only the last release stops the bridge.
func TestSharedBridgeStopsOnlyWhenEmpty(t *testing.T) {
	const arnA = testSessionARN
	const arnB = "arn:aws:devicefarm:us-west-2:123456789012:session:070fc3ca-7ec1-4741-9c1f-d3e044efc506/bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"
	f := &bridgeFake{serialOf: func(arn string) string {
		if arn == arnA {
			return "12345DFDEVICE"
		}
		return "67890DFDEVICE"
	}}
	drv := f.driver()
	ctx := context.Background()
	ha, err := drv.Connect(ctx, cloud.TunnelReservation{SessionID: arnA})
	if err != nil {
		t.Fatal(err)
	}
	hb, err := drv.Connect(ctx, cloud.TunnelReservation{SessionID: arnB})
	if err != nil {
		t.Fatal(err)
	}
	if ha.Serial == hb.Serial {
		t.Fatalf("both sessions got serial %q", ha.Serial)
	}

	if err := ha.Close(); err != nil {
		t.Fatal(err)
	}
	if n := f.count("bridge stop"); n != 0 {
		t.Fatalf("bridge stopped while session B is still attached (%d stops): %v", n, f.dcCalls())
	}
	if up, devs := f.state(); !up || len(devs) != 1 || devs[0].arn != arnB {
		t.Fatalf("after releasing A: up=%v devices=%v", up, devs)
	}

	// Releasing A through the provider path (aws stop + local cleanup) is the
	// same: B survives.
	if err := drv.Release(ctx, cloud.TunnelReservation{SessionID: arnA}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("bridge stop"); n != 0 {
		t.Fatalf("Release of A stopped the shared bridge: %v", f.dcCalls())
	}

	if err := hb.Close(); err != nil {
		t.Fatal(err)
	}
	if n := f.count("bridge stop"); n != 1 {
		t.Fatalf("bridge stops = %d after the last device left, want 1: %v", n, f.dcCalls())
	}
}

func TestRelease(t *testing.T) {
	res := cloud.TunnelReservation{SessionID: testSessionARN}

	t.Run("empty session ID is a no-op", func(t *testing.T) {
		drv := NewDriver(Config{FindAWS: fakeFinder(""), Getenv: emptyEnv})
		if err := drv.Release(context.Background(), cloud.TunnelReservation{}); err != nil {
			t.Fatalf("Release(empty) = %v, want nil", err)
		}
	})

	t.Run("rejects invalid session ARN", func(t *testing.T) {
		f := &bridgeFake{}
		if err := f.driver().Release(context.Background(), cloud.TunnelReservation{SessionID: "--bad"}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("err = %v, want ErrBadRequest", err)
		}
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("CLI ran %d times", n)
		}
	})

	t.Run("stops the billed session first, then device remove and bridge stop", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver()
		h, err := drv.Connect(context.Background(), res)
		if err != nil {
			t.Fatal(err)
		}
		_ = h // a restart loses the handle: Release alone must clean the bridge
		before := len(f.snapshot())
		if err := drv.Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		calls := f.snapshot()[before:]
		if len(calls) < 3 || calls[0].bin != fakeAWSBin || !contains(calls[0].args, "stop-remote-access-session") {
			t.Fatalf("first call after Release must be aws stop-remote-access-session: %+v", calls)
		}
		var dc []string
		for _, c := range calls[1:] {
			if c.bin == fakeAWSBin && contains(c.args, "export-credentials") {
				if len(dc) != 0 {
					t.Fatalf("export-credentials ran after devicefarm-connect calls %v", dc)
				}
				continue
			}
			if c.bin != fakeDCBin {
				t.Fatalf("unexpected call %+v", c)
			}
			dc = append(dc, strings.Join(c.args, " "))
		}
		want := []string{"device remove --session-arn " + testSessionARN, "device list --json", "bridge stop"}
		if !reflect.DeepEqual(dc, want) {
			t.Fatalf("local cleanup = %v, want %v", dc, want)
		}
		if up, devs := f.state(); up || len(devs) != 0 {
			t.Fatalf("bridge still up=%v devices=%v", up, devs)
		}
	})

	t.Run("a stopped bridge is not an error", func(t *testing.T) {
		f := &bridgeFake{} // never connected: `device remove` says the bridge is not running
		if err := f.driver().Release(context.Background(), res); err != nil {
			t.Fatalf("Release = %v", err)
		}
		if len(f.awsStopsSnapshot()) != 1 {
			t.Fatal("aws stop did not run")
		}
		// `device list` would start a bridge on loupe's adb port: never ask.
		if got := f.dcCalls(); !reflect.DeepEqual(got, []string{"device remove --session-arn " + testSessionARN}) {
			t.Fatalf("devicefarm-connect calls = %v, want only the remove", got)
		}
		if up, _ := f.state(); up {
			t.Fatal("Release started a bridge")
		}
	})

	t.Run("local cleanup failure never fails or skips the billed stop", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, removeStderr: "devicefarm-connect: error: bridge crashed\ncause: socket closed", stopStderr: "devicefarm-connect: error: permission denied"}
		if err := f.driver().Release(context.Background(), res); err != nil {
			t.Fatalf("Release = %v, want nil: only the aws stop decides", err)
		}
		if len(f.awsStopsSnapshot()) != 1 {
			t.Fatal("aws stop did not run")
		}
	})

	t.Run("missing devicefarm-connect still stops the session", func(t *testing.T) {
		f := &bridgeFake{}
		drv := f.driver(func(c *Config) { c.FindConnect = fakeFinder("") })
		if err := drv.Release(context.Background(), res); err != nil {
			t.Fatalf("Release = %v", err)
		}
		if len(f.awsStopsSnapshot()) != 1 || f.count("") != 0 {
			t.Fatalf("calls = %v", f.snapshot())
		}
	})

	t.Run("a failed aws stop is returned, and the bridge is still cleaned up", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true, devices: []fakeDevice{{serial: "12345DFDEVICE", arn: testSessionARN}}}
		drv := f.driver(func(c *Config) {
			inner := c.RunCLI
			c.RunCLI = func(ctx context.Context, bin string, args []string, env []string) (string, string, error) {
				if bin == fakeAWSBin && contains(args, "stop-remote-access-session") {
					return "", "An error occurred (ServiceAccountException) when calling StopRemoteAccessSession: internal error", errors.New("exit 254")
				}
				return inner(ctx, bin, args, env)
			}
		})
		if err := drv.Release(context.Background(), res); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream so the manager retries", err)
		}
		if up, _ := f.state(); up {
			t.Fatalf("bridge left running after a failed stop: %v", f.dcCalls())
		}
	})

	t.Run("treats NotFoundException as idempotent success", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				return "", "An error occurred (NotFoundException) when calling the StopRemoteAccessSession operation: Session not found", errors.New("exit 254")
			},
		})
		if err := drv.Release(context.Background(), res); err != nil {
			t.Fatalf("Release(NotFoundException) = %v, want nil", err)
		}
	})
}

func (f *bridgeFake) awsStopsSnapshot() []cliCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cliCall(nil), f.awsStops...)
}

// Release must use the profile the session was reserved under. Billing runs
// against the account that created the session; the profile configured now
// may be another account entirely.
func TestReleaseUsesTheReservedProfile(t *testing.T) {
	configured := func(profile string) func(*Config) {
		return func(c *Config) {
			cs, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "creds.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := cs.Set(ProviderID, cloud.Credentials{Profile: profile}); err != nil {
				t.Fatal(err)
			}
			c.Creds = cs
		}
	}
	stopArgs := func(f *bridgeFake) []string {
		stops := f.awsStopsSnapshot()
		if len(stops) != 1 {
			t.Fatalf("aws stops = %d", len(stops))
		}
		return stops[0].args
	}
	dcProfiles := func(f *bridgeFake) []string {
		var out []string
		for _, c := range f.snapshot() {
			if c.bin == fakeDCBin {
				for _, e := range c.env {
					if strings.HasPrefix(e, "AWS_PROFILE=") {
						out = append(out, e)
					}
				}
			}
		}
		return out
	}

	t.Run("reserved profile beats the profile configured now", func(t *testing.T) {
		f := &bridgeFake{bridgeUp: true}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": "profile-a"}}
		if err := f.driver(configured("profile-b")).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		args := stopArgs(f)
		if len(args) < 2 || args[0] != "--profile" || args[1] != "profile-a" {
			t.Fatalf("stop args = %v, want --profile profile-a", args)
		}
		for _, e := range dcProfiles(f) {
			if e != "AWS_PROFILE=profile-a" {
				t.Fatalf("devicefarm-connect ran with %s, want profile-a", e)
			}
		}
		if len(dcProfiles(f)) == 0 {
			t.Fatal("devicefarm-connect cleanup never ran with a profile")
		}
	})

	t.Run("reserved profile beats AWS_PROFILE in the environment", func(t *testing.T) {
		f := &bridgeFake{}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": "profile-a"}}
		drv := f.driver(func(c *Config) {
			c.Getenv = func(k string) string {
				if k == "AWS_PROFILE" {
					return "env-profile"
				}
				return ""
			}
		})
		if err := drv.Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		if args := stopArgs(f); args[1] != "profile-a" {
			t.Fatalf("stop args = %v", args)
		}
	})

	t.Run("an explicitly empty reserved profile stays the default chain", func(t *testing.T) {
		f := &bridgeFake{}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": ""}}
		if err := f.driver(configured("profile-b")).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		if args := stopArgs(f); args[0] != "devicefarm" {
			t.Fatalf("stop args = %v, want no --profile", args)
		}
	})

	t.Run("a record from before the key existed uses the configured profile", func(t *testing.T) {
		f := &bridgeFake{}
		res := cloud.TunnelReservation{SessionID: testSessionARN}
		if err := f.driver(configured("profile-b")).Release(context.Background(), res); err != nil {
			t.Fatal(err)
		}
		if args := stopArgs(f); args[1] != "profile-b" {
			t.Fatalf("stop args = %v", args)
		}
	})

	t.Run("a bad reserved profile is refused before any CLI runs", func(t *testing.T) {
		f := &bridgeFake{}
		res := cloud.TunnelReservation{SessionID: testSessionARN, Metadata: map[string]string{"profile": "--evil"}}
		if err := f.driver().Release(context.Background(), res); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("err = %v", err)
		}
		if len(f.snapshot()) != 0 {
			t.Fatalf("CLI ran: %v", f.snapshot())
		}
	})
}

func TestReservationRecordsItsProfile(t *testing.T) {
	cs, err := cloud.NewCredStore(filepath.Join(t.TempDir(), "creds.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Set(ProviderID, cloud.Credentials{Profile: "profile-a"}); err != nil {
		t.Fatal(err)
	}
	f := &bridgeFake{}
	var recorded []cloud.TunnelReservation
	ctx := cloud.WithReservationRecorder(context.Background(), func(r cloud.TunnelReservation) error {
		recorded = append(recorded, r)
		return nil
	})
	res, err := f.driver(func(c *Config) { c.Creds = cs }).Reserve(ctx, cloud.StartRequest{Scope: testProjectARN, DeviceID: testDeviceARN})
	if err != nil {
		t.Fatal(err)
	}
	if res.Metadata["profile"] != "profile-a" {
		t.Fatalf("final reservation metadata = %v", res.Metadata)
	}
	if len(recorded) != 1 || recorded[0].Metadata["profile"] != "profile-a" {
		t.Fatalf("early-recorded reservation = %+v: a crash before Reserve returns would lose the profile", recorded)
	}
	// Every aws call of that Reserve ran under the profile.
	for _, c := range f.snapshot() {
		if c.bin == fakeAWSBin && (len(c.args) < 2 || c.args[0] != "--profile" || c.args[1] != "profile-a") {
			t.Fatalf("aws call without the profile: %v", c.args)
		}
	}
}

// End to end through the manager: a session reserved under profile A is
// reloaded after a restart in which profile B is configured. The orphan
// release must still run as A.
func TestOrphanReleaseAfterRestartUsesReservedProfile(t *testing.T) {
	dir := t.TempDir()
	credsFor := func(profile string) *cloud.CredStore {
		cs, err := cloud.NewCredStore(filepath.Join(dir, "creds-"+profile+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.Set(ProviderID, cloud.Credentials{Profile: profile}); err != nil {
			t.Fatal(err)
		}
		return cs
	}
	statePath := filepath.Join(dir, "cloud-aws.json")

	f1 := &bridgeFake{}
	mgr1, err := NewProvider(Config{
		StatePath: statePath, Creds: credsFor("profile-a"),
		FindAWS: fakeFinder(fakeAWSBin), FindConnect: fakeFinder(fakeDCBin), Getenv: emptyEnv,
		PollInterval: time.Millisecond, ConnectTimeout: time.Second,
		Presence: func(string) string { return "device" }, RunCLI: f1.run,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr1.Start(context.Background(), cloud.StartRequest{Platform: "android", DeviceID: testDeviceARN, Scope: testProjectARN}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "session active", func() bool {
		ss, _ := mgr1.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	// "Restart": a second manager reads a copy of the state under profile B.
	restartPath := filepath.Join(dir, "restarted.json")
	if err := os.WriteFile(restartPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f2 := &bridgeFake{bridgeUp: true, devices: []fakeDevice{{serial: "12345DFDEVICE", arn: testSessionARN}}}
	mgr2, err := NewProvider(Config{
		StatePath: restartPath, Creds: credsFor("profile-b"),
		FindAWS: fakeFinder(fakeAWSBin), FindConnect: fakeFinder(fakeDCBin), Getenv: emptyEnv,
		PollInterval: time.Millisecond, ConnectTimeout: time.Second,
		Presence: func(string) string { return "device" }, RunCLI: f2.run,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "orphan stop", func() bool { return len(f2.awsStopsSnapshot()) == 1 })
	stop := f2.awsStopsSnapshot()[0]
	if len(stop.args) < 2 || stop.args[0] != "--profile" || stop.args[1] != "profile-a" {
		t.Fatalf("orphan release ran with %v, want --profile profile-a (profile-b is configured now)", stop.args)
	}
	waitFor(t, "orphan bridge cleanup", func() bool { up, _ := f2.state(); return !up })
	for _, c := range f2.snapshot() {
		// `bridge status` is the restart probe (seedBridge): it carries no
		// credentials because it never talks to AWS.
		if c.bin == fakeDCBin && !contains(c.args, "status") && !envHas(c.env, "AWS_PROFILE=profile-a") {
			t.Fatalf("devicefarm-connect %v ran with env %v, want profile-a", c.args, c.env)
		}
	}
	mgr1.StopAll(context.Background())
	_ = mgr2
}

// A real process, not a RunFunc fake: `device add` leaves a background bridge
// holding the inherited stdout/stderr. Piped capture would block until that
// bridge exits; the temp-file capture returns when `device add` itself does.
func TestDefaultRunCLIDoesNotWaitForABackgroundBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a /bin/sh script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "devicefarm-connect")
	script := "#!/bin/sh\n" +
		"if [ \"$1 $2\" = \"device add\" ]; then\n" +
		"  sleep 30 &\n" + // the "bridge": inherits stdout and stderr, outlives this command
		"  echo \"devicefarm-connect listening on port 5037 with connected device: Pixel\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo \"devicefarm-connect: error: bad command\" >&2\n" +
		"exit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, _, err := defaultRunCLI(context.Background(), bin, []string{"device", "add", "--session-arn", testSessionARN}, nil)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || !strings.Contains(r.out, "listening on port 5037") {
			t.Fatalf("out=%q err=%v", r.out, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("defaultRunCLI blocked on the background bridge's inherited pipes")
	}
}

func TestCLIFailureText(t *testing.T) {
	err := errors.New("exit status 1")
	got := cliFailure("", "devicefarm-connect: error: bridge is not running\ncause: no process\nfix: run bridge start", err)
	for _, want := range []string{"bridge is not running", "no process", "run bridge start"} {
		if !strings.Contains(got, want) {
			t.Errorf("cliFailure = %q, missing %q", got, want)
		}
	}
	// The aws CLI's own format is unchanged.
	got = cliFailure("", "An error occurred (AccessDenied) when calling X: nope", err)
	if !strings.Contains(got, "AccessDenied") {
		t.Errorf("cliFailure = %q", got)
	}
}

func TestParseDeviceList(t *testing.T) {
	devs, err := parseDeviceList(`{"devices":[{"name":"Pixel","serial":"12345DFDEVICE","sessionArn":"` + testSessionARN + `"}]}`)
	if err != nil || len(devs) != 1 || devs[0].Serial != "12345DFDEVICE" || devs[0].SessionARN != testSessionARN {
		t.Fatalf("devs=%+v err=%v", devs, err)
	}
	if devs, err := parseDeviceList(`{"devices":[]}`); err != nil || len(devs) != 0 {
		t.Fatalf("empty list: devs=%+v err=%v", devs, err)
	}
	for _, bad := range []string{"", "not json", "{broken", `{"devices":"x"}`} {
		if _, err := parseDeviceList(bad); err == nil {
			t.Errorf("parseDeviceList(%q) accepted", bad)
		}
	}
}

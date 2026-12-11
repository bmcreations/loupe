package awsdf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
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
	testEndpoint    = "wss://devicefarm.us-west-2.amazonaws.com/sessions/aaaaaaaa"
)

type cliCall struct {
	bin  string
	args []string
	env  []string
}

type fakeTunnelProc struct {
	pr     *io.PipeReader
	pw     *io.PipeWriter
	closed atomic.Bool
	once   sync.Once
}

func newFakeTunnelProc() *fakeTunnelProc {
	pr, pw := io.Pipe()
	return &fakeTunnelProc{pr: pr, pw: pw}
}

func (f *fakeTunnelProc) Output() io.ReadCloser { return f.pr }

func (f *fakeTunnelProc) Close() error {
	f.once.Do(func() {
		f.closed.Store(true)
		_ = f.pw.Close()
		_ = f.pr.Close()
	})
	return nil
}

func (f *fakeTunnelProc) writeLine(s string) {
	_, _ = io.WriteString(f.pw, s+"\n")
}

func (f *fakeTunnelProc) finish() {
	_ = f.pw.Close()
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
		"arn:aws:devicefarm:us-west-2:123456789012:session:a/b/c",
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

	for _, ok := range []string{testEndpoint, "https://example.amazonaws.com/session"} {
		if !ValidEndpoint(ok) {
			t.Errorf("ValidEndpoint(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "http://insecure.example.com", "file:///etc/passwd", "-https://x", "wss://bad host/a"} {
		if ValidEndpoint(bad) {
			t.Errorf("ValidEndpoint(%q) = true, want false", bad)
		}
	}
}

func TestFindBinaries(t *testing.T) {
	dir := t.TempDir()
	awsFile := filepath.Join(dir, "aws")
	dcFile := filepath.Join(dir, "device-connect")
	if err := os.WriteFile(awsFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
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
		if !strings.Contains(acct.CLIUpgrade, "aws") || !strings.Contains(acct.CLIUpgrade, "device-connect") {
			t.Fatalf("CLIUpgrade = %q, expected aws and device-connect instructions", acct.CLIUpgrade)
		}
		if acct.Region != "us-west-2" {
			t.Fatalf("Region = %q, want us-west-2", acct.Region)
		}
		if called {
			t.Fatalf("CLI runner should not be called when aws CLI is missing")
		}
	})

	t.Run("aws installed but device-connect missing", func(t *testing.T) {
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
			t.Fatalf("CLIInstalled = true, want false when device-connect is missing")
		}
		if !strings.Contains(acct.CLIUpgrade, "device-connect") {
			t.Fatalf("CLIUpgrade = %q, want mention of device-connect", acct.CLIUpgrade)
		}
		if !acct.SignedIn || acct.Email != "alice@example.com" || acct.Org != "123456789012" {
			t.Fatalf("unexpected account identity: %+v", acct)
		}
		if !reflect.DeepEqual(acct.Scopes, []string{testProjectARN}) {
			t.Fatalf("Scopes = %v, want [%s]", acct.Scopes, testProjectARN)
		}
	})

	t.Run("signed in with pagination and env profile precedence", func(t *testing.T) {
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
			FindConnect: fakeFinder("/fake/device-connect"),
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
				case strings.Contains(joined, "list-projects") && !strings.Contains(joined, "--next-token"):
					return fmt.Sprintf(`{"projects":[{"arn":%q,"name":"P1"}],"nextToken":"page2"}`, testProjectARN), "", nil
				case strings.Contains(joined, "list-projects") && strings.Contains(joined, "--next-token page2"):
					return fmt.Sprintf(`{"projects":[{"arn":%q,"name":"P2"}]}`, testProjectARN2), "", nil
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
		if len(calls) != 3 {
			t.Fatalf("got %d calls, want 3", len(calls))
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
			FindConnect: fakeFinder("/fake/device-connect"),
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
			FindConnect: fakeFinder("/fake/device-connect"),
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
		FindConnect: fakeFinder("/fake/device-connect"),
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
	t.Run("filters android remote-access devices and handles pagination and scope", func(t *testing.T) {
		var calls []cliCall
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/device-connect"),
			Getenv:      emptyEnv,
			RunCLI: func(_ context.Context, bin string, args []string, _ []string) (string, string, error) {
				calls = append(calls, cliCall{bin: bin, args: append([]string(nil), args...)})
				joined := strings.Join(args, " ")
				if !strings.Contains(joined, "--next-token") {
					return fmt.Sprintf(`{
						"devices": [
							{"arn":%q,"name":"Google Pixel 8","platform":"ANDROID","os":"14","formFactor":"PHONE","remoteAccessEnabled":true,"availability":"HIGHLY_AVAILABLE"},
							{"arn":"arn:aws:devicefarm:us-west-2::device:IOS111","name":"iPhone 15","platform":"IOS","os":"17.4","formFactor":"PHONE","remoteAccessEnabled":true,"availability":"AVAILABLE"},
							{"arn":"arn:aws:devicefarm:us-west-2::device:NOREMOTE","name":"Old Android","platform":"ANDROID","os":"11","formFactor":"PHONE","remoteAccessEnabled":false,"availability":"AVAILABLE"}
						],
						"nextToken": "tok-2"
					}`, testDeviceARN), "", nil
				}
				return fmt.Sprintf(`{
					"devices": [
						{"arn":%q,"name":"Samsung Galaxy Tab S9","platform":"ANDROID","os":"14","formFactor":"TABLET","remoteAccessEnabled":true,"availability":"BUSY"}
					]
				}`, testDeviceARN2), "", nil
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
		if len(calls) != 2 {
			t.Fatalf("calls = %d, want 2", len(calls))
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

func TestFullLifecycleViaADBTunnelManager(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "aws-state.json")

	var mu sync.Mutex
	var cliCalls []cliCall
	var tunnelArgs []string
	var tunnelEnv []string
	pollCount := 0
	var activeProc *fakeTunnelProc
	var endedTargets []string

	mgr, err := NewProvider(Config{
		StatePath:    statePath,
		FindAWS:      fakeFinder("/fake/aws"),
		FindConnect:  fakeFinder("/fake/device-connect"),
		Getenv:       emptyEnv,
		PollInterval: time.Millisecond,
		Presence:     func(string) string { return "device" },
		EndTarget: func(id, reason string) {
			mu.Lock()
			endedTargets = append(endedTargets, id+":"+reason)
			mu.Unlock()
		},
		RunCLI: func(_ context.Context, bin string, args []string, env []string) (string, string, error) {
			mu.Lock()
			cliCalls = append(cliCalls, cliCall{bin: bin, args: append([]string(nil), args...), env: env})
			mu.Unlock()

			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "create-remote-access-session"):
				return fmt.Sprintf(`{
					"remoteAccessSession": {
						"arn": %q,
						"status": "PENDING",
						"device": {"arn": %q, "name": "Google Pixel 8", "os": "14"}
					}
				}`, testSessionARN, testDeviceARN), "", nil
			case strings.Contains(joined, "get-remote-access-session"):
				mu.Lock()
				pollCount++
				n := pollCount
				mu.Unlock()
				if n == 1 {
					return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"PREPARING"}}`, testSessionARN), "", nil
				}
				return fmt.Sprintf(`{
					"remoteAccessSession": {
						"arn": %q,
						"status": "RUNNING",
						"hostAddress": "10.0.1.42",
						"endpoint": %q,
						"device": {"arn": %q, "name": "Google Pixel 8", "os": "14"}
					}
				}`, testSessionARN, testEndpoint, testDeviceARN), "", nil
			case strings.Contains(joined, "stop-remote-access-session"):
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"STOPPING"}}`, testSessionARN), "", nil
			default:
				return "", "unexpected command: " + joined, errors.New("unexpected")
			}
		},
		StartTunnel: func(_ context.Context, _ string, args []string, env []string) (TunnelProcess, error) {
			proc := newFakeTunnelProc()
			mu.Lock()
			tunnelArgs = append([]string(nil), args...)
			tunnelEnv = append([]string(nil), env...)
			activeProc = proc
			mu.Unlock()
			go func() {
				proc.writeLine("Connecting to AWS Device Farm session...")
				proc.writeLine("Forwarding ADB on localhost:15555")
			}()
			return proc, nil
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	resp, err := mgr.Start(context.Background(), cloud.StartRequest{
		Platform: "android",
		DeviceID: testDeviceARN,
		Scope:    testProjectARN,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if resp.Key == "" {
		t.Fatalf("Start returned empty key")
	}

	waitFor(t, "session active", func() bool {
		ss, _ := mgr.Sessions(context.Background(), false)
		return len(ss) == 1 && ss[0].State == cloud.StateActive
	})

	ss, err := mgr.Sessions(context.Background(), false)
	if err != nil || len(ss) != 1 {
		t.Fatalf("Sessions = (%+v, %v)", ss, err)
	}
	s := ss[0]
	if s.Provider != "aws" || s.SessionID != testSessionARN || s.Target != "localhost:15555" || s.Model != "Google Pixel 8" || s.OSVersion != "14" || s.Scope != testProjectARN {
		t.Fatalf("active session = %+v", s)
	}

	// Verify Decorations attach Cloud info to localhost:15555.
	decs := mgr.Decorations()
	if len(decs) != 1 || decs[0].MatchTargetID != "localhost:15555" || decs[0].Info.Provider != "aws" || decs[0].Info.SessionID != testSessionARN {
		t.Fatalf("Decorations = %+v", decs)
	}

	// Verify state file persisted hostAddress and endpoint metadata.
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var saved []struct {
		Res cloud.TunnelReservation `json:"res"`
	}
	if err := json.Unmarshal(rawState, &saved); err != nil || len(saved) != 1 {
		t.Fatalf("saved state = %s (err=%v)", string(rawState), err)
	}
	if saved[0].Res.DeviceKind != "device" || saved[0].Res.Metadata["hostAddress"] != "10.0.1.42" || saved[0].Res.Metadata["endpoint"] != testEndpoint {
		t.Fatalf("saved reservation = %+v", saved[0].Res)
	}

	// Verify device-connect received session ARN, region, and endpoint.
	mu.Lock()
	gotTunnelArgs := append([]string(nil), tunnelArgs...)
	gotTunnelEnv := append([]string(nil), tunnelEnv...)
	proc := activeProc
	mu.Unlock()
	wantTunnelArgs := []string{"--session-arn", testSessionARN, "--region", "us-west-2", "--endpoint", testEndpoint}
	if !reflect.DeepEqual(gotTunnelArgs, wantTunnelArgs) {
		t.Fatalf("device-connect args = %v, want %v", gotTunnelArgs, wantTunnelArgs)
	}
	if !reflect.DeepEqual(gotTunnelEnv, []string{"AWS_REGION=us-west-2"}) {
		t.Fatalf("device-connect env = %v", gotTunnelEnv)
	}

	// Verify create-remote-access-session included --interaction-mode NO_VIDEO.
	mu.Lock()
	createArgs := append([]string(nil), cliCalls[0].args...)
	mu.Unlock()
	wantCreate := []string{
		"devicefarm", "create-remote-access-session",
		"--region", "us-west-2",
		"--project-arn", testProjectARN,
		"--device-arn", testDeviceARN,
		"--interaction-mode", "NO_VIDEO",
		"--output", "json",
	}
	if !reflect.DeepEqual(createArgs, wantCreate) {
		t.Fatalf("create args = %v, want %v", createArgs, wantCreate)
	}

	// Stop kills the tunnel process, ends the target, and calls stop-remote-access-session.
	afterStop, err := mgr.Stop(context.Background(), resp.Key)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(afterStop) != 0 {
		t.Fatalf("sessions after Stop = %+v, want empty", afterStop)
	}
	if !proc.closed.Load() {
		t.Fatalf("expected device-connect process to be closed on Stop")
	}

	mu.Lock()
	lastCall := cliCalls[len(cliCalls)-1]
	ended := append([]string(nil), endedTargets...)
	mu.Unlock()
	wantStop := []string{"devicefarm", "stop-remote-access-session", "--region", "us-west-2", "--arn", testSessionARN, "--output", "json"}
	if !reflect.DeepEqual(lastCall.args, wantStop) {
		t.Fatalf("stop args = %v, want %v", lastCall.args, wantStop)
	}
	if !reflect.DeepEqual(ended, []string{"localhost:15555:shutDown"}) {
		t.Fatalf("endedTargets = %v", ended)
	}
}

func TestReserveErrorsAndCancellation(t *testing.T) {
	t.Run("rejects invalid ARNs before invoking CLI", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS:     fakeFinder("/fake/aws"),
			FindConnect: fakeFinder("/fake/device-connect"),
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

	t.Run("fails fast when device-connect is missing", func(t *testing.T) {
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
			t.Fatalf("must not create billed session when device-connect is missing")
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
			FindConnect:  fakeFinder("/fake/device-connect"),
			Getenv:       emptyEnv,
			PollInterval: time.Millisecond,
			RunCLI: func(_ context.Context, _ string, args []string, _ []string) (string, string, error) {
				return fmt.Sprintf(`{"remoteAccessSession":{"arn":%q,"status":"RUNNING","hostAddress":"10.0.0.9","endpoint":%q}}`, testSessionARN, testEndpoint), "", nil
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
			FindConnect:  fakeFinder("/fake/device-connect"),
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
			FindConnect:  fakeFinder("/fake/device-connect"),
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
				FindConnect:  fakeFinder("/fake/device-connect"),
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

func TestConnectParsingAndErrors(t *testing.T) {
	t.Run("ParseTunnelSerial formats", func(t *testing.T) {
		cases := map[string]string{
			"Forwarding ADB on localhost:5555":       "localhost:5555",
			"ADB listening at 127.0.0.1:15555 ready": "127.0.0.1:15555",
			"Device connected on port 5557":          "",
			"Connecting to port 443":                 "",
			"tunnel via localhost:443":               "",
			"forwarding 127.0.0.1:0443":              "",
			"no port here":                           "",
			"invalid port localhost:0":               "",
			"overflow port localhost:99999":          "",
		}
		for in, want := range cases {
			if got := ParseTunnelSerial(in); got != want {
				t.Errorf("ParseTunnelSerial(%q) = %q, want %q", in, got, want)
			}
		}
	})

	t.Run("rejects invalid session ARN and endpoint", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindConnect: fakeFinder("/fake/device-connect"),
			Getenv:      emptyEnv,
			StartTunnel: func(context.Context, string, []string, []string) (TunnelProcess, error) {
				called = true
				return nil, nil
			},
		})
		if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: "bad"}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("bad session ARN err = %v, want ErrBadRequest", err)
		}
		if _, err := drv.Connect(context.Background(), cloud.TunnelReservation{
			SessionID: testSessionARN,
			Metadata:  map[string]string{"endpoint": "http://insecure"},
		}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("bad endpoint err = %v, want ErrBadRequest", err)
		}
		if called {
			t.Fatalf("StartTunnel must not be called for invalid inputs")
		}
	})

	t.Run("process exits without serial", func(t *testing.T) {
		proc := newFakeTunnelProc()
		drv := NewDriver(Config{
			FindConnect: fakeFinder("/fake/device-connect"),
			Getenv:      emptyEnv,
			StartTunnel: func(context.Context, string, []string, []string) (TunnelProcess, error) {
				go func() {
					proc.writeLine("ERROR: remote debugging disabled")
					proc.finish()
				}()
				return proc, nil
			},
		})
		_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
		if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "remote debugging disabled") {
			t.Fatalf("err = %v, want ErrUpstream with error line", err)
		}
		if !proc.closed.Load() {
			t.Fatalf("expected process closed on failure")
		}
	})

	t.Run("timeout kills subprocess", func(t *testing.T) {
		proc := newFakeTunnelProc()
		drv := NewDriver(Config{
			FindConnect:    fakeFinder("/fake/device-connect"),
			Getenv:         emptyEnv,
			ConnectTimeout: 20 * time.Millisecond,
			StartTunnel: func(context.Context, string, []string, []string) (TunnelProcess, error) {
				return proc, nil
			},
		})
		_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
		if !errors.Is(err, cloud.ErrUpstream) || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("err = %v, want timeout ErrUpstream", err)
		}
		if !proc.closed.Load() {
			t.Fatalf("expected process killed on timeout")
		}
	})
}

func TestRelease(t *testing.T) {
	t.Run("empty session ID is a no-op", func(t *testing.T) {
		drv := NewDriver(Config{FindAWS: fakeFinder(""), Getenv: emptyEnv})
		if err := drv.Release(context.Background(), cloud.TunnelReservation{}); err != nil {
			t.Fatalf("Release(empty) = %v, want nil", err)
		}
	})

	t.Run("rejects invalid session ARN", func(t *testing.T) {
		called := false
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				called = true
				return "", "", nil
			},
		})
		if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: "--bad"}); !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("err = %v, want ErrBadRequest", err)
		}
		if called {
			t.Fatalf("CLI must not be called for invalid session ARN")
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
		if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN}); err != nil {
			t.Fatalf("Release(NotFoundException) = %v, want nil", err)
		}
	})

	t.Run("upstream error returns ErrUpstream", func(t *testing.T) {
		drv := NewDriver(Config{
			FindAWS: fakeFinder("/fake/aws"),
			Getenv:  emptyEnv,
			RunCLI: func(context.Context, string, []string, []string) (string, string, error) {
				return "", "An error occurred (ServiceAccountException) when calling StopRemoteAccessSession: internal error", errors.New("exit 254")
			},
		})
		if err := drv.Release(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN}); !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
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
		drv, called := newDrv("/fake/aws", "/fake/device-connect")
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
		drv, _ := newDrv("/fake/aws", "/fake/device-connect")
		for _, plat := range []string{"ios", "iOS", "web"} {
			err := drv.Preflight(context.Background(), cloud.StartRequest{Platform: plat, Scope: testProjectARN, DeviceID: testDeviceARN})
			if !errors.Is(err, cloud.ErrBadRequest) {
				t.Errorf("platform %q: err = %v, want ErrBadRequest", plat, err)
			}
		}
	})

	t.Run("rejects bad ARNs with ErrBadRequest", func(t *testing.T) {
		drv, _ := newDrv("/fake/aws", "/fake/device-connect")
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
			"no aws":            {"", "/fake/device-connect"},
			"no device-connect": {"/fake/aws", ""},
			"neither":           {"", ""},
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
			FindConnect: fakeFinder("/fake/device-connect"),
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
		FindConnect: fakeFinder("/fake/device-connect"),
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
		FindAWS: fakeFinder("/fake/aws"),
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

func TestConnectIgnoresUnrelatedPortMessages(t *testing.T) {
	t.Run("skips port 443 chatter until a loopback serial appears", func(t *testing.T) {
		proc := newFakeTunnelProc()
		drv := NewDriver(Config{
			FindConnect: fakeFinder("/fake/device-connect"),
			Getenv:      emptyEnv,
			StartTunnel: func(context.Context, string, []string, []string) (TunnelProcess, error) {
				go func() {
					proc.writeLine("Connecting to port 443")
					proc.writeLine("TLS handshake with localhost:443 done")
					proc.writeLine("Forwarding ADB on localhost:5555")
				}()
				return proc, nil
			},
		})
		h, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
		if err != nil {
			t.Fatal(err)
		}
		if h.Serial != "localhost:5555" {
			t.Fatalf("Serial = %q, want localhost:5555", h.Serial)
		}
		_ = h.Close()
	})

	t.Run("only unrelated port lines is a failure, not an activation", func(t *testing.T) {
		proc := newFakeTunnelProc()
		drv := NewDriver(Config{
			FindConnect: fakeFinder("/fake/device-connect"),
			Getenv:      emptyEnv,
			StartTunnel: func(context.Context, string, []string, []string) (TunnelProcess, error) {
				go func() {
					proc.writeLine("Connecting to port 443")
					proc.finish()
				}()
				return proc, nil
			},
		})
		_, err := drv.Connect(context.Background(), cloud.TunnelReservation{SessionID: testSessionARN})
		if !errors.Is(err, cloud.ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		if !proc.closed.Load() {
			t.Fatal("process must be closed")
		}
	})
}

func TestValidTunnelSerial(t *testing.T) {
	for s, want := range map[string]bool{
		"localhost:5555":    true,
		"127.0.0.1:15555":   true,
		"localhost:1024":    true,
		"localhost:443":     false,
		"localhost:0":       false,
		"localhost:65536":   false,
		"localhost:05555":   false,
		"192.168.0.2:5555":  false,
		"example.com:5555":  false,
		"localhost":         false,
		"":                  false,
		"localhost:5555 -x": false,
	} {
		if got := ValidTunnelSerial(s); got != want {
			t.Errorf("ValidTunnelSerial(%q) = %v, want %v", s, got, want)
		}
	}
}

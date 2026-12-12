package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

// Account, sign-in and sign-out, with the CLI as the only way to verify
// credentials. These cover what the earlier HTTP-based suite did: the account
// state at each step, input validation, a rejected key that is never stored
// and never echoed, the 0600 credential file, and SignOut clearing it.

func signInDriver(t *testing.T, cli *fakeCLI, cliPresent *bool) (*Driver, *cloud.CredStore, string) {
	t.Helper()
	cs, credPath := newTestCredStore(t)
	cfg := driverConfig(cli, "")
	cfg.Creds = cs
	cfg.Getenv = emptyEnv
	cfg.FindCLI = func() string {
		if *cliPresent {
			return "/usr/local/bin/browserstack"
		}
		return ""
	}
	return fastDriver(NewDriver(cfg)), cs, credPath
}

func TestSignInSignOutAccountAndSecretRedaction(t *testing.T) {
	const (
		user   = "alice_bs"
		secret = "super-secret-access-key-98765"
	)
	cli := newFakeCLI(t)
	cliPresent := false
	d, cs, credPath := signInDriver(t, cli, &cliPresent)

	// Signed out with no CLI: the upgrade hint is populated.
	acct := d.Account(context.Background())
	if acct.CLIInstalled || acct.SignedIn || acct.Email != "" || acct.AuthMethod != "" {
		t.Fatalf("initial Account = %+v", acct)
	}
	if acct.CLIUpgrade == "" {
		t.Fatal("expected a CLIUpgrade hint when the CLI is missing")
	}

	// Input validation never reaches the CLI and never echoes the key.
	for _, req := range []cloud.SignInRequest{
		{},
		{Username: user},
		{AccessKey: secret},
		{Username: "bad:user", AccessKey: secret},
		{Username: "bad\nuser", AccessKey: secret},
		{Username: "bad user", AccessKey: secret},
		{Username: user, AccessKey: "bad\nkey"},
	} {
		_, _, err := d.SignIn(context.Background(), req)
		if !errors.Is(err, cloud.ErrBadRequest) {
			t.Fatalf("SignIn(%+v) = %v, want ErrBadRequest", req, err)
		}
		assertNoSecretLeak(t, "validation error", err.Error(), req.AccessKey, req.Username)
	}
	if n := len(cli.allCalls()); n != 0 {
		t.Fatalf("CLI ran %d times for invalid input", n)
	}

	// Valid input without the CLI installed: it cannot be verified, so it is not stored.
	if _, _, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: user, AccessKey: secret}); !errors.Is(err, cloud.ErrNotInstalled) {
		t.Fatalf("SignIn without CLI = %v, want ErrNotInstalled", err)
	}
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatal("SignIn without the CLI stored credentials")
	}
	cliPresent = true

	// The CLI rejects the key and repeats it in its own output: 401, not
	// stored, and the key does not come back in the error.
	const badKey = "wrong-secret-key-xyz"
	cli.devicesText = "Error: 401 Unauthorized: invalid access key " + badKey
	_, _, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: user, AccessKey: badKey})
	if err == nil {
		t.Fatal("expected an error for rejected credentials")
	}
	if got := cloud.HTTPStatus(err); got != http.StatusUnauthorized {
		t.Fatalf("HTTPStatus = %d, want 401 (err=%v)", got, err)
	}
	assertNoSecretLeak(t, "401 error", err.Error(), badKey, user)
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatal("a rejected SignIn stored credentials")
	}
	cli.devicesText = ""

	// Accepted: 200, stored in the 0600 file, AccountStatus carries no secret.
	status, acct, err := d.SignIn(context.Background(), cloud.SignInRequest{Username: user, AccessKey: secret})
	if err != nil || status != http.StatusOK {
		t.Fatalf("SignIn = %d, %v", status, err)
	}
	if !acct.CLIInstalled || acct.CLIUpgrade != "" || !acct.SignedIn || acct.Email != user || acct.AuthMethod != "stored" {
		t.Fatalf("signed-in Account = %+v", acct)
	}
	raw, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "AccountStatus JSON", string(raw), secret, user)
	for _, c := range cli.callsFor("devices") {
		assertNoSecretLeak(t, "devices args", strings.Join(c.args, " "), secret, user)
	}
	fi, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("stat credential file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential file mode = %o, want 0600", perm)
	}

	// SignOut clears the store and the account state.
	acct, err = d.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if acct.SignedIn || acct.Email != "" || acct.AuthMethod != "" {
		t.Fatalf("Account after SignOut = %+v", acct)
	}
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatal("stored credentials survived SignOut")
	}
	// Signing out twice is not an error.
	if _, err := d.SignOut(context.Background()); err != nil {
		t.Fatalf("second SignOut: %v", err)
	}
}

// Credentials that come from the environment are not the store's to remove:
// SignOut leaves the account signed in through the environment.
func TestSignOutKeepsEnvironmentCredentials(t *testing.T) {
	cs, _ := newTestCredStore(t)
	if err := cs.Set(ProviderID, cloud.Credentials{Username: "stored_user", AccessKey: "stored-key"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	cfg := driverConfig(newFakeCLI(t), "")
	cfg.Creds = cs
	d := NewDriver(cfg) // driverConfig's environment carries testUser/testSecret

	acct, err := d.SignOut(context.Background())
	if err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if _, ok := cs.Get(ProviderID); ok {
		t.Fatal("stored credentials survived SignOut")
	}
	if !acct.SignedIn || acct.Email != testUser || acct.AuthMethod != "env" {
		t.Fatalf("Account after SignOut = %+v, want the environment credentials", acct)
	}
	raw, _ := json.Marshal(acct)
	assertNoSecretLeak(t, "AccountStatus JSON", string(raw), testSecret, testUser)
}

// A failed connect whose CLI output repeats the access key must not carry the
// key into the Reserve error, the partial reservation, or the stop error.
func TestCLIFailureTextIsRedactedEverywhere(t *testing.T) {
	r := newRig(t)
	r.cli.failBeforeBanner = "Error: 401 Unauthorized: bad key " + testSecret + " for " + testUser
	res, _, err := r.reserve(s23Request())
	if err == nil {
		t.Fatal("Reserve succeeded")
	}
	assertNoSecretLeak(t, "Reserve error", err.Error(), testSecret, "")
	raw, _ := json.Marshal(res)
	assertNoSecretLeak(t, "reservation", string(raw), testSecret, "")
	if got := cloud.HTTPStatus(err); got != http.StatusUnauthorized {
		t.Fatalf("HTTPStatus = %d, want 401 (%v)", got, err)
	}

	// A release that fails with the key in its output.
	r2 := newRig(t)
	good, _, err := r2.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r2.cli.stopText = "Error: upstream refused key " + testSecret
	err = r2.drv.Release(context.Background(), good)
	if err == nil {
		t.Fatal("Release succeeded although stop failed")
	}
	assertNoSecretLeak(t, "Release error", err.Error(), testSecret, "")
}

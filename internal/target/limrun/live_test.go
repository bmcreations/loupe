package limrun

import (
	"context"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
)

// lim0780Whoami is `lim whoami --json` as lim 0.78.0 printed it against a real
// account (permissions trimmed). "organization" is an object here.
const lim0780Whoami = `{
  "type": "organization",
  "organization": {
    "id": "org_test0000000000000000000000",
    "displayName": "Acme's Organization"
  },
  "permissions": ["ios:*:all", "android:*:all"]
}`

func TestAccountReadsLim078WhoamiOrg(t *testing.T) {
	creds, err := cloud.NewCredStore(t.TempDir() + "/creds.json")
	if err != nil {
		t.Fatal(err)
	}
	p := newLimProvider(t, Config{
		Creds: creds,
		RunCLI: func(_ context.Context, _ []string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "whoami" {
				return []byte(lim0780Whoami), nil
			}
			return nil, nil
		},
	})
	acct := p.Account(context.Background())
	if !acct.CLIInstalled || !acct.SignedIn || acct.AuthMethod != string(cloud.AuthCLI) {
		t.Fatalf("Account = %+v, want a signed-in CLI account", acct)
	}
	if acct.Org != "Acme's Organization" {
		t.Fatalf("Org = %q, want the organization's displayName", acct.Org)
	}
}

func TestWhoamiShapes(t *testing.T) {
	cases := []struct {
		name, in, org, email string
		authed               bool
	}{
		{"lim 0.78 org", lim0780Whoami, "Acme's Organization", "", true},
		{"flat legacy", `{"authenticated":true,"email":"a@b.test","org":"Acme"}`, "Acme", "a@b.test", true},
		// whoami.js prints user {id,email} and the user's defaultOrganization as
		// "organization" for a user credential.
		{"lim 0.78 user", `{"type":"user","user":{"id":"usr_1","email":"u@b.test"},"organization":{"id":"org_1","displayName":"Acme"},"permissions":[]}`, "Acme", "u@b.test", true},
		{"empty object", `{}`, "", "", false},
	}
	for _, c := range cases {
		var w limWhoami
		if err := w.UnmarshalJSON([]byte(c.in)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := firstNonEmpty(w.Org, w.OrgName, w.Organization); got != c.org {
			t.Errorf("%s: org = %q, want %q", c.name, got, c.org)
		}
		if w.Email != c.email || w.Authenticated != c.authed {
			t.Errorf("%s: email=%q authed=%v, want %q %v", c.name, w.Email, w.Authenticated, c.email, c.authed)
		}
	}
}

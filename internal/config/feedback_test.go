package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func on() *bool  { b := true; return &b }
func off() *bool { b := false; return &b }

// setting > LOUPE_FEEDBACK > LOUPE_INSTALL_SOURCE > on.
func TestResolveFeedbackRelay(t *testing.T) {
	cases := []struct {
		name    string
		setting *bool
		env     FeedbackEnv
		on      bool
		source  string
		reason  string
	}{
		{"nothing set", nil, FeedbackEnv{}, true, FeedbackFromDefault, "on: loupe was installed by you"},
		{"install source", nil, FeedbackEnv{InstallSource: "handset"}, false, FeedbackFromInstallSource, "off: installed by handset"},
		{"env off", nil, FeedbackEnv{Feedback: "0"}, false, FeedbackFromEnv, "off: LOUPE_FEEDBACK=0"},
		{"env on beats install source", nil, FeedbackEnv{Feedback: "1", InstallSource: "handset"}, true, FeedbackFromEnv, "on: LOUPE_FEEDBACK=1"},
		{"env off beats install source", nil, FeedbackEnv{Feedback: "false", InstallSource: "handset"}, false, FeedbackFromEnv, "off: LOUPE_FEEDBACK=false"},
		{"unreadable env is off", nil, FeedbackEnv{Feedback: "maybe"}, false, FeedbackFromEnv, `off: LOUPE_FEEDBACK="maybe" is not 1 or 0`},
		{"setting on beats env and install source", on(), FeedbackEnv{Feedback: "0", InstallSource: "handset"}, true, FeedbackFromSetting, "on: the feedbackRelay setting is on"},
		{"setting off beats env and default", off(), FeedbackEnv{Feedback: "1"}, false, FeedbackFromSetting, "off: the feedbackRelay setting is off"},
		{"odd install source is not quoted", nil, FeedbackEnv{InstallSource: "a b\nc"}, false, FeedbackFromInstallSource, "off: installed by another app"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveFeedbackRelay(c.setting, c.env)
			if got.On != c.on || got.Source != c.source || !strings.HasPrefix(got.Reason, c.reason) {
				t.Fatalf("got %+v, want on=%v source=%s reason %q", got, c.on, c.source, c.reason)
			}
		})
	}
}

func TestReadFeedbackEnv(t *testing.T) {
	env := map[string]string{EnvFeedback: " 0 ", EnvInstallSource: "handset"}
	got := ReadFeedbackEnv(func(k string) string { return env[k] })
	if got != (FeedbackEnv{Feedback: "0", InstallSource: "handset"}) {
		t.Fatalf("got %+v", got)
	}
}

// The default leaves feedbackRelay unset, so the environment decides.
func TestFeedbackRelayIsUnsetByDefault(t *testing.T) {
	if Default().FeedbackRelay != nil {
		t.Fatal("feedbackRelay is set by default")
	}
}

// Builds before this one saved "feedbackRelay": false into every new file.
// That reads as the person's choice and stays off: loupe cannot tell it from
// one, and turning it on would send reports nobody agreed to.
func TestSavedFalseStaysSet(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"maxFps":60,"feedbackRelay":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FeedbackRelay == nil || *cfg.FeedbackRelay {
		t.Fatalf("feedbackRelay = %v, want a set false", cfg.FeedbackRelay)
	}
}

// Saving unset leaves the key out; a patch of null unsets it again.
func TestFeedbackRelayUnsetRoundTrips(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := Save(p, Default()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); strings.Contains(string(b), "feedbackRelay") {
		t.Fatalf("saved default holds feedbackRelay: %s", b)
	}
	base := Default()
	base.FeedbackRelay = on()
	next, _, err := Merge(base, []byte(`{"feedbackRelay":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if next.FeedbackRelay != nil {
		t.Fatalf("after null: %v", *next.FeedbackRelay)
	}
	next, _, err = Merge(base, []byte(`{"maxFps":30}`))
	if err != nil || next.FeedbackRelay == nil || !*next.FeedbackRelay {
		t.Fatalf("an unrelated patch changed feedbackRelay: %v %v", next.FeedbackRelay, err)
	}
}

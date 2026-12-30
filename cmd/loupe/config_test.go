package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/config"
)

// fakeFlags mirrors the subset of main's flag set that settle inspects. It is
// a separate FlagSet so a test can decide what was "given on the command line"
// without touching the process-wide one.
func fakeFlags(t *testing.T, args ...string) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	def := config.Default()
	fs.Int("max-fps", def.MaxFPS, "")
	fs.Int("bitrate", def.BitRate, "")
	fs.String("addr", def.Addr, "")
	fs.String("adb", "", "")
	fs.String("embed-ancestors", strings.Join(def.EmbedAncestors, ","), "")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return fs
}

func TestSettleWritesDefaultsOnFirstRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")

	got, cfg, _, err := settle(fakeFlags(t), path)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got != path {
		t.Errorf("path = %q, want %q", got, path)
	}
	if !reflect.DeepEqual(cfg, config.Default()) {
		t.Errorf("cfg = %+v, want defaults", cfg)
	}

	// The file has to exist afterwards, or a settings UI opens on a path that
	// is not there and has nothing to show.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	var onDisk config.Config
	if err := json.Unmarshal(b, &onDisk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(onDisk, config.Default()) {
		t.Errorf("on disk = %+v, want defaults", onDisk)
	}
}

func TestSettleReportsOnlyExplicitFlagsAsPinned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")

	// -max-fps is given, -bitrate is not. A flag left at its default must not
	// pin: that would make every setting permanently unwritable through the API.
	_, _, pinned, err := settle(fakeFlags(t, "-max-fps", "30"), path)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !pinned["maxFps"] {
		t.Error("maxFps: given explicitly, want pinned")
	}
	if pinned["bitRate"] {
		t.Error("bitRate: not given, want unpinned")
	}
	if pinned["addr"] {
		t.Error("addr: not given, want unpinned")
	}
}

func TestSettleIgnoresFlagsThatAreNotSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")

	// -adb is a machine detail, not a setting. It has no config field, and
	// naming one anyway would put a key in the response that cannot be written.
	_, _, pinned, err := settle(fakeFlags(t, "-adb", "/usr/bin/adb"), path)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if len(pinned) != 0 {
		t.Errorf("pinned = %v, want empty", pinned)
	}
}

func TestSettleKeepsGoingWhenTheFileIsUnreadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A corrupt file must not stop the server booting. Streaming is the point;
	// settings are not worth refusing to start over.
	_, cfg, _, err := settle(fakeFlags(t), path)
	if err == nil {
		t.Error("want an error describing the unreadable file")
	}
	want := config.Default()
	want.EmbedAncestors = config.Ancestors{}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("cfg = %+v, want defaults with no embedAncestors", cfg)
	}
}

// Who may frame the embedded view is checked at startup wherever the list came
// from, and a list that cannot be read never becomes a wider one.
func TestEmbedAncestorsInForce(t *testing.T) {
	const flagName = "-embed-ancestors"
	def := config.Default().EmbedAncestors
	for _, tc := range []struct {
		name, file string
		args       []string
		want       config.Ancestors
		refusedBy  string // "" when it starts, "file" or the flag's name
	}{
		{name: "neither", file: `{}`, want: def},
		{name: "file", file: `{"embedAncestors":["https://a.example"]}`, want: config.Ancestors{"https://a.example"}},
		{name: "file, empty", file: `{"embedAncestors":[]}`, want: config.Ancestors{}},
		{name: "file, any https site", file: `{"embedAncestors":["vscode-webview:","https:"]}`, refusedBy: "file"},
		{name: "file, wildcard", file: `{"embedAncestors":["*"]}`, refusedBy: "file"},
		{name: "file, ends the directive", file: `{"embedAncestors":["a:; script-src *"]}`, refusedBy: "file"},
		{name: "file, a string", file: `{"embedAncestors":"https://a.example"}`, want: config.Ancestors{}},
		{name: "file, null", file: `{"embedAncestors":null}`, want: config.Ancestors{}},
		{name: "file, not JSON", file: `{`, want: config.Ancestors{}},

		{name: "flag", file: `{}`, args: []string{flagName, "https://b.example, vscode-file:"}, want: config.Ancestors{"https://b.example", "vscode-file:"}},
		{name: "flag, empty", file: `{}`, args: []string{flagName, ""}, want: config.Ancestors{}},
		{name: "flag, any https site", file: `{}`, args: []string{flagName, "vscode-webview:,https:"}, refusedBy: flagName},
		{name: "flag, wildcard", file: `{}`, args: []string{flagName, "*"}, refusedBy: flagName},
		{name: "flag, JSON", file: `{}`, args: []string{flagName, `["https://b.example"]`}, refusedBy: flagName},
		{name: "flag over a bad file", file: `{"embedAncestors":["*"]}`, args: []string{flagName, "vscode-file:"}, want: config.Ancestors{"vscode-file:"}},
		{name: "bad flag over a good file", file: `{"embedAncestors":["https://a.example"]}`, args: []string{flagName, "*"}, refusedBy: flagName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			fs := fakeFlags(t, tc.args...)
			// An unreadable file is a warning; what matters is the list after it.
			_, cfg, pinned, _ := settle(fs, path)
			got, err := embedAncestorsInForce(path, cfg, fs.Lookup("embed-ancestors").Value.String(), pinned["embedAncestors"])
			if tc.refusedBy != "" {
				from := tc.refusedBy
				if from == "file" {
					from = path
				}
				if err == nil || got != nil || !strings.HasPrefix(err.Error(), from+": ") {
					t.Fatalf("= %v, %v; want an error naming %s", got, err, from)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("= %#v, %v; want %#v", got, err, tc.want)
			}
		})
	}
}

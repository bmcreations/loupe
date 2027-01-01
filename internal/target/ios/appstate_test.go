package ios

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"howett.net/plist"
)

func TestPrivacyServices(t *testing.T) {
	for _, service := range strings.Fields("all calendar contacts-limited contacts location location-always photos-add photos media-library microphone motion reminders siri") {
		for _, action := range []string{"reset", "grant", "revoke"} {
			err := CheckPrivacy("com.example.app", service, action)
			if (err != nil) != (service == "all" && action != "reset") {
				t.Errorf("%s %s: %v", action, service, err)
			}
		}
	}
	for _, name := range []string{"", "-all", "a/b", "com.bad;name", "com.bad'", "com.bad\n", strings.Repeat("a", 256)} {
		if CheckPrivacy(name, "photos", "grant") == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if err := CheckPrivacy("com.example.app", "camera", "grant"); err == nil || !strings.Contains(err.Error(), "photos-add") {
		t.Fatal(err)
	}
	if CheckPrivacy("com.example.app", "photos", "delete") == nil {
		t.Fatal("bad action")
	}
}

func TestClearOnlyVerifiedContainer(t *testing.T) {
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(data, "Containers", "Data", "Application")
	dir := filepath.Join(root, "11223344-1111-1111-1111-111111111111")
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(dir, 0700))
	must(os.WriteFile(filepath.Join(outside, "keep"), nil, 0600))
	must(os.WriteFile(filepath.Join(dir, "marker"), nil, 0600))
	must(os.Symlink(outside, filepath.Join(dir, "link")))
	alias := filepath.Join(root, "11223344-2222-2222-2222-222222222222")
	must(os.Symlink(dir, alias))
	metadata, err := plist.Marshal(map[string]string{"MCMMetadataIdentifier": "dev.example.test"}, plist.BinaryFormat)
	must(err)
	file := filepath.Join(dir, ".com.apple.mobile_container_manager.metadata.plist")
	must(os.WriteFile(file, metadata, 0600))
	for _, path := range []string{outside, data, root, alias, dir + "/../" + filepath.Base(dir), dir + "/link"} {
		if clearContainer(data, path, "dev.example.test") == nil {
			t.Errorf("accepted %s", path)
		}
	}
	if clearContainer(data, dir, "dev.example.other") == nil {
		t.Fatal("wrong app")
	}
	_, err = os.Stat(filepath.Join(dir, "marker"))
	must(err)
	must(clearContainer(data, dir, "dev.example.test"))
	_, err = os.Stat(filepath.Join(outside, "keep"))
	must(err)
	_, err = os.Stat(file)
	must(err)
	if _, err = os.Stat(filepath.Join(dir, "marker")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestPrivacyDecision(t *testing.T) {
	if _, err := privacyDecision("photos", "3"); !errors.Is(err, ErrUnsupportedPrivacyDecision) {
		t.Fatal(err)
	}
	if v, err := privacyDecision("contacts", "3"); v != "limited" || err != nil {
		t.Fatal(v, err)
	}
	for _, out := range []string{"2\n0", "garbled"} {
		if _, err := privacyDecision("photos", out); err == nil || errors.Is(err, ErrUnsupportedPrivacyDecision) {
			t.Fatal(out, err)
		}
	}
}

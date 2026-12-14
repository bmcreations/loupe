package camfeed

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// isolateLookup clears every helper source but the registered one: no
// $LOUPE_CAMFEED, no .build in the working directory, and no registration
// left over from another test. (The test binary has no loupe-camfeed beside
// it.)
func isolateLookup(t *testing.T) {
	t.Helper()
	t.Setenv("LOUPE_CAMFEED", "")
	t.Chdir(t.TempDir())
	Unregister()
	t.Cleanup(Unregister)
}

// stubVerify stands in for codesign: it accepts while *ok is true, and
// counts its calls.
func stubVerify(t *testing.T, ok *atomic.Bool) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	old := verifyHelper
	verifyHelper = func(string) error {
		calls.Add(1)
		if ok.Load() {
			return nil
		}
		return ErrHelperSignature
	}
	t.Cleanup(func() { verifyHelper = old })
	return calls
}

// registeredScript writes an executable loupe-camfeed that answers "ready"
// and copies its stdin to the returned out file.
func registeredScript(t *testing.T) (script, out string) {
	t.Helper()
	dir := t.TempDir()
	out = filepath.Join(dir, "stdin")
	script = filepath.Join(dir, helperName)
	body := "#!/bin/sh\necho ready\nexec cat > " + out + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, out
}

func TestRegisteredHelperIsFound(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	stubVerify(t, &ok)
	if _, err := findHelper(); !errors.Is(err, ErrNoHelper) {
		t.Fatalf("findHelper before Register = %v; want ErrNoHelper", err)
	}
	script, _ := registeredScript(t)
	if err := Register(script); err != nil {
		t.Fatal(err)
	}
	if got := Registered(); got != script {
		t.Fatalf("Registered = %q; want %q", got, script)
	}
	if got, err := findHelper(); err != nil || got != (helperChoice{path: script, registered: true}) {
		t.Fatalf("findHelper = %+v, %v; want the registered %q", got, err, script)
	}
	Unregister()
	if _, err := findHelper(); !errors.Is(err, ErrNoHelper) {
		t.Fatalf("findHelper after Unregister = %v; want ErrNoHelper", err)
	}
}

func TestEnvBeatsTheRegisteredHelper(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	stubVerify(t, &ok)
	script, _ := registeredScript(t)
	if err := Register(script); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOUPE_CAMFEED", "/opt/elsewhere/loupe-camfeed")
	if got, _ := findHelper(); got != (helperChoice{path: "/opt/elsewhere/loupe-camfeed"}) {
		t.Fatalf("findHelper = %+v; want $LOUPE_CAMFEED first, not marked registered", got)
	}
}

func TestRegisterRefusesWhatIsNotAHelperFile(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	calls := stubVerify(t, &ok)
	script, _ := registeredScript(t)
	dir := t.TempDir()

	other := filepath.Join(dir, "camfeed")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, helperName)
	if err := os.Symlink(script, link); err != nil {
		t.Fatal(err)
	}
	plainDir := t.TempDir()
	plain := filepath.Join(plainDir, helperName)
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	asDir := filepath.Join(t.TempDir(), helperName)
	if err := os.Mkdir(asDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"empty":          "",
		"relative":       filepath.Join(".build", helperName),
		"unclean":        filepath.Dir(script) + "/../" + filepath.Base(filepath.Dir(script)) + "/" + helperName,
		"another name":   other,
		"symlink":        link,
		"not executable": plain,
		"directory":      asDir,
		"missing":        filepath.Join(t.TempDir(), helperName),
	} {
		t.Run(name, func(t *testing.T) {
			err := Register(path)
			if !errors.Is(err, ErrBadHelper) {
				t.Fatalf("Register(%q) = %v; want ErrBadHelper", path, err)
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("codesign ran %d times on files that failed the file check", n)
	}
	if got := Registered(); got != "" {
		t.Errorf("Registered = %q after only refusals", got)
	}
}

func TestRegisterRefusesABadSignature(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	stubVerify(t, &ok)
	script, _ := registeredScript(t)
	if err := Register(script); !errors.Is(err, ErrHelperSignature) {
		t.Fatalf("Register = %v; want ErrHelperSignature", err)
	}
	if got := Registered(); got != "" {
		t.Fatalf("Registered = %q after a refused signature", got)
	}
}

func TestRegisterKeepsTheOldHelperWhenTheNewOneFails(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	stubVerify(t, &ok)
	good, _ := registeredScript(t)
	if err := Register(good); err != nil {
		t.Fatal(err)
	}
	ok.Store(false)
	bad, _ := registeredScript(t)
	if err := Register(bad); err == nil {
		t.Fatal("Register of a badly signed helper succeeded")
	}
	if got := Registered(); got != good {
		t.Fatalf("Registered = %q; want the earlier %q kept", got, good)
	}
}

func TestRegisteredHelperRuns(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	calls := stubVerify(t, &ok)
	script, out := registeredScript(t)
	if err := Register(script); err != nil {
		t.Fatal(err)
	}
	f := &Feed{}
	if err := f.Send([]byte("one")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, framed([]byte("one")))
	f.Stop()
	// Once at Register, once again before the helper ran.
	if n := calls.Load(); n != 2 {
		t.Fatalf("codesign ran %d times; want 2", n)
	}
}

// A helper replaced after Handset registered it is checked again before it
// runs: it does not run, the registration goes, and the next frame finds no
// helper at once.
func TestRegisteredHelperIsCheckedBeforeItRuns(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	stubVerify(t, &ok)
	script, out := registeredScript(t)
	if err := Register(script); err != nil {
		t.Fatal(err)
	}
	ok.Store(false)
	f := &Feed{}
	if err := f.Send([]byte("one")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for Registered() != "" {
		if time.Now().After(deadline) {
			t.Fatal("the registration stayed after its helper failed the check")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.Send([]byte("two")); !errors.Is(err, ErrNoHelper) {
		t.Fatalf("Send = %v; want ErrNoHelper", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("the helper ran after failing its signature check")
	}
}

// Handset reconnecting while a feed starts registers another copy of the
// helper between the start and its lookup. The copy the lookup picks is the
// one checked before it runs, so a copy replaced after its POST does not
// run on the strength of the first copy's registration.
func TestRegistrationChangedDuringLookupIsChecked(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	var mu sync.Mutex
	var checked []string
	old := verifyHelper
	verifyHelper = func(path string) error {
		mu.Lock()
		checked = append(checked, path)
		mu.Unlock()
		if ok.Load() {
			return nil
		}
		return ErrHelperSignature
	}
	t.Cleanup(func() { verifyHelper = old })

	first, firstOut := registeredScript(t)
	if err := Register(first); err != nil {
		t.Fatal(err)
	}
	second, secondOut := registeredScript(t)
	lookup := findHelper
	findHelper = func() (helperChoice, error) {
		// The reconnect's POST passes, then the file at that path is
		// replaced before the helper starts.
		if err := Register(second); err != nil {
			t.Error(err)
		}
		ok.Store(false)
		return lookup()
	}
	t.Cleanup(func() { findHelper = lookup })

	h, err := startHelper()
	if h != nil {
		h.close()
	}
	if !errors.Is(err, ErrNoHelper) {
		t.Fatalf("startHelper = %v; want ErrNoHelper from the re-check", err)
	}
	mu.Lock()
	got := append([]string(nil), checked...)
	mu.Unlock()
	if want := []string{first, second, second}; !slices.Equal(got, want) {
		t.Fatalf("codesign checked %q; want %q (each Register, then the chosen copy before it runs)", got, want)
	}
	if Registered() != "" {
		t.Fatal("the registration stayed after its helper failed the check")
	}
	for _, out := range []string{firstOut, secondOut} {
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("a helper ran (%s exists)", out)
		}
	}
}

// A registered helper whose file is gone (Handset deleted or moved) is no
// helper, at once and without codesign.
func TestStaleRegisteredHelperIsNoHelper(t *testing.T) {
	isolateLookup(t)
	var ok atomic.Bool
	ok.Store(true)
	calls := stubVerify(t, &ok)
	script, _ := registeredScript(t)
	if err := Register(script); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	f := &Feed{}
	start := time.Now()
	err := f.Send([]byte("one"))
	if !errors.Is(err, ErrNoHelper) {
		t.Fatalf("Send = %v; want ErrNoHelper", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Send took %v to report no helper", d)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("codesign ran %d times; want only the one at Register", n)
	}
}

// The real codesign check: an Apple-signed binary that is not loupe-camfeed
// fails it, and so does a script with the right name.
func TestVerifyHelperRefusesOtherCode(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS only")
	}
	script, _ := registeredScript(t)
	for _, path := range []string{"/bin/echo", script} {
		err := verifyHelper(path)
		if !errors.Is(err, ErrHelperSignature) {
			t.Fatalf("verifyHelper(%s) = %v; want ErrHelperSignature", path, err)
		}
		// A requirement codesign cannot parse fails every file too, so a
		// refusal proves nothing unless the requirement itself was read.
		if strings.Contains(err.Error(), "syntax") || strings.Contains(err.Error(), "invalid or corrupted") {
			t.Fatalf("codesign did not read the requirement: %v", err)
		}
	}
}

// The real codesign check passes Handset's own helper, where Handset is
// installed.
func TestVerifyHelperAcceptsHandsetsHelper(t *testing.T) {
	const installed = "/Applications/Handset.app/Contents/Helpers/" + helperName
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS only")
	}
	if _, err := os.Stat(installed); err != nil {
		t.Skip("Handset is not installed")
	}
	if err := verifyHelper(installed); err != nil {
		t.Fatalf("verifyHelper(%s) = %v", installed, err)
	}
}

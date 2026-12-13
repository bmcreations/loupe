//go:build !windows

package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The JDK search runs each candidate home at most once: the server's own
// JAVA_HOME already ran with the server's environment, and JavaHomes can list
// one home twice.
func TestAVDManagerJavaTriesEachHomeOnce(t *testing.T) {
	inherited, d1, d2 := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("JAVA_HOME", inherited)
	runs := filepath.Join(t.TempDir(), "runs")
	stub := avdManagerStub(t, `echo "$JAVA_HOME" >> "`+runs+`"
exit 1`)
	_, why := avdManagerJava(DeviceCreatorConfig{AVDManager: stub, AVDHome: t.TempDir(),
		JavaHomes: func() []string { return []string{inherited, d1, "", d1 + "/", d2} }})
	if why == "" {
		t.Fatal("avdmanager ran, want every run to fail")
	}
	b, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(b))
	want := []string{inherited, d1, d2}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("runs with JAVA_HOME %q, want %q", got, want)
	}
}

// Every run the search makes happens before the HTTP listener starts, so one
// deadline bounds them all: several JDKs whose avdmanager hangs cost one
// discovery timeout, not one check timeout each.
func TestAVDManagerJavaSharesOneDeadline(t *testing.T) {
	t.Setenv("JAVA_HOME", "")
	oldCheck, oldDiscovery := avdManagerCheckTimeout, avdManagerDiscoveryTimeout
	avdManagerCheckTimeout, avdManagerDiscoveryTimeout = 400*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() { avdManagerCheckTimeout, avdManagerDiscoveryTimeout = oldCheck, oldDiscovery })
	runs := filepath.Join(t.TempDir(), "runs")
	stub := avdManagerStub(t, `echo "$JAVA_HOME" >> "`+runs+`"
exec sleep 5`)
	homes := []string{t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()}

	start := time.Now()
	_, why := avdManagerJava(DeviceCreatorConfig{AVDManager: stub, AVDHome: t.TempDir(),
		JavaHomes: func() []string { return homes }})
	took := time.Since(start)
	if why == "" {
		t.Fatal("avdmanager ran, want every run to time out")
	}
	// Five runs at the check timeout each would take two seconds.
	if took > 1500*time.Millisecond {
		t.Errorf("search took %s, want about the %s discovery timeout", took, avdManagerDiscoveryTimeout)
	}
	b, _ := os.ReadFile(runs)
	if n := len(strings.Split(strings.TrimSpace(string(b)), "\n")); n > 2 {
		t.Errorf("%d runs started, want the server's own and at most one JDK inside the deadline", n)
	}
}

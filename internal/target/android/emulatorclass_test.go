package android

import (
	"strings"
	"testing"
)

// The rows L12 and L13 read from `ps -axww -o pid=,args=` on a Mac running
// two simulators (Handset .claude/state/apksim-acceptance-l12 and -l13): the
// launcher loupe starts and the pack's front end it runs, one process group.
const (
	realLauncher = "/Users/someone/.android/bin/android-cli apksim -- adbd --instance loupe-l13-phone --port 5557"
	realFrontEnd = "/Users/someone/.android/cli/packs/1.1.17205650/apksim/bin/apksim adbd --instance loupe-l13-phone --port 5557"
)

func TestDroidsimAdbdReadsTheLauncherAndTheFrontEnd(t *testing.T) {
	for _, line := range []string{realLauncher, realFrontEnd} {
		inst, port, ok := DroidsimAdbd(strings.Fields(line), "")
		if !ok || inst != "loupe-l13-phone" || port != 5557 {
			t.Errorf("DroidsimAdbd(%q) = %q, %d, %v", line, inst, port, ok)
		}
	}
	// The CLI loupe was told to use counts under any name.
	inst, port, ok := DroidsimAdbd(strings.Fields("/opt/tools/gcli apksim -- adbd --instance loupe-x --port=6001"), "/opt/tools/gcli")
	if !ok || inst != "loupe-x" || port != 6001 {
		t.Errorf("configured CLI = %q, %d, %v", inst, port, ok)
	}
}

// A shell, an editor or a grep whose command text holds the whole launch line
// is split by ps into the same words. Only a launcher or front end with the
// adbd subcommand in its place is adbd.
func TestDroidsimAdbdRefusesACommandThatOnlyQuotesTheLaunchLine(t *testing.T) {
	for _, line := range []string{
		"/bin/sh -c android apksim -- adbd --instance loupe-phone --port 6191",
		"/bin/zsh -c " + realLauncher,
		"grep android apksim -- adbd --instance loupe-phone --port 6191",
		"tail -f /tmp/log " + realFrontEnd,
		"/usr/bin/android avd list apksim -- adbd --instance loupe-phone --port 6191",
		"/usr/bin/android apksim install -- adbd --instance loupe-phone --port 6191",
		"/x/apksim/bin/apksim install adbd --instance loupe-phone --port 6191",
		"/usr/bin/android apksim -- --instance loupe-phone adbd --port 6191",
	} {
		if inst, port, ok := DroidsimAdbd(strings.Fields(line), ""); ok {
			t.Errorf("DroidsimAdbd(%q) = %q, %d, true; want no match", line, inst, port)
		}
	}
	// --instance and --port before the subcommand belong to someone else.
	if inst, port, ok := DroidsimAdbd(strings.Fields("/usr/bin/android --port 1 apksim -- adbd"), ""); ok {
		t.Errorf("flags before the subcommand: %q, %d, true", inst, port)
	}
}

func TestADroidsimPortQuotedByAShellDoesNotCount(t *testing.T) {
	withProcessTable(t, procs(
		"/bin/sh -c android apksim -- adbd --instance loupe-pixel --port 5561",
		"grep "+packApksim+" adbd --port 5561",
	))
	r := newFakeResolver()
	got := resolveOne(t, r, emu("emulator-5560", "offline", "1"))
	if got.Class != EmulatorPending {
		t.Errorf("Class = %q, want pending", got.Class)
	}
}

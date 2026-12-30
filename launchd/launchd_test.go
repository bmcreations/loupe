//go:build !windows

// Package launchd holds the checkout's agent: the plist agent-install writes
// and, in these tests, the Makefile target and loupe-supervisor.sh that run
// it. Every launchctl, lsof, ps and go they call is a stub, so nothing here
// touches a real agent, listener or build.
package launchd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const devLabel = "dev.bmcreations.loupe.dev"

// stubs writes the programs the Makefile and the supervisor call into a bin
// directory and returns it with the state directory they read and log to.
// Each call is appended to state/calls.
func stubs(t *testing.T) (bin, state string) {
	t.Helper()
	dir := t.TempDir()
	bin, state = filepath.Join(dir, "bin"), filepath.Join(dir, "state")
	for _, d := range []string{bin, state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	scripts := map[string]string{
		// print answers from state/print-<label>, as a loaded job would, and
		// fails as launchctl does for a label that is not loaded.
		"launchctl": `echo "launchctl $*" >> "$STUB/calls"
if [ "$1" = print ]; then
	f="$STUB/print-$(basename "$2")"
	[ -f "$f" ] && { cat "$f"; exit 0; }
	exit 113
fi
exit 0`,
		"lsof": `echo "lsof $*" >> "$STUB/calls"
[ -f "$STUB/listeners" ] && cat "$STUB/listeners"
exit 0`,
		"ps": `case "$2" in
ppid=) cat "$STUB/ppid-$4" 2>/dev/null ;;
comm=) cat "$STUB/comm-$4" 2>/dev/null ;;
esac
exit 0`,
		"go":    `echo "go $*" >> "$STUB/calls"; : > loupe`,
		"id":    `echo 501`,
		"sleep": `/bin/sleep 0.01`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin, state
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string, mode os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, mode); err != nil {
		t.Fatal(err)
	}
}

// env is the test's environment with PATH, HOME and STUB replaced and make's
// own variables dropped, so a `make test` running this does not leak in.
func env(bin, home, state string, extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "PATH", "HOME", "STUB", "MAKEFLAGS", "MAKELEVEL", "MFLAGS", "GOFLAGS":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+home, "STUB="+state)
	return append(out, extra...)
}

type install struct {
	root, home, state string
	out               string
	err               error
}

// agentInstall runs `make agent-install` in a copy of the checkout's
// Makefile and plist, after setup has written what the stubs report.
func agentInstall(t *testing.T, setup func(home, state string)) install {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("no make")
	}
	bin, state := stubs(t)
	root := filepath.Join(t.TempDir(), "checkout")
	home := filepath.Join(t.TempDir(), "home")
	copyFile(t, "../Makefile", filepath.Join(root, "Makefile"), 0o644)
	copyFile(t, devLabel+".plist", filepath.Join(root, "launchd", devLabel+".plist"), 0o644)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(home, state)
	}
	cmd := exec.Command("make", "-C", root, "agent-install")
	cmd.Env = env(bin, home, state)
	out, err := cmd.CombinedOutput()
	return install{root: root, home: home, state: state, out: string(out), err: err}
}

func (in install) calls(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(in.state, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// refused checks that agent-install stopped before it built, wrote the
// plist, or unloaded or loaded anything.
func (in install) refused(t *testing.T) {
	t.Helper()
	if in.err == nil {
		t.Fatalf("agent-install succeeded; want a refusal:\n%s", in.out)
	}
	for _, c := range in.calls(t) {
		if strings.HasPrefix(c, "go ") || strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") {
			t.Errorf("refused agent-install still ran %q", c)
		}
	}
	if _, err := os.Stat(filepath.Join(in.root, "loupe")); err == nil {
		t.Error("refused agent-install rewrote ./loupe")
	}
	if _, err := os.Stat(filepath.Join(in.home, "Library", "LaunchAgents", devLabel+".plist")); err == nil {
		t.Error("refused agent-install wrote its plist")
	}
	if strings.Contains(in.out, "launchctl bootout") {
		t.Errorf("refusal tells the user to unload a label:\n%s", in.out)
	}
}

// A checkout's supervisor still loaded under dev.bmcreations.loupe watches
// its own ./loupe. agent-install stops before building, so a build here
// cannot restart that one, and it does not unload the label.
func TestAgentInstallStopsForASupervisorUnderTheOldLabel(t *testing.T) {
	in := agentInstall(t, func(home, state string) {
		write(t, filepath.Join(state, "print-dev.bmcreations.loupe"),
			"gui/501/dev.bmcreations.loupe = {\n\tprogram = /Users/me/old-checkout/loupe-supervisor.sh\n\tpid = 900\n}\n")
	})
	in.refused(t)
	if !strings.Contains(in.out, "/Users/me/old-checkout/loupe-supervisor.sh") || !strings.Contains(in.out, "does not unload") {
		t.Errorf("refusal does not name the supervisor or say it is left loaded:\n%s", in.out)
	}
}

// The plist under the old label, not loaded, would load at the next login.
func TestAgentInstallStopsForAnOldLabelPlist(t *testing.T) {
	in := agentInstall(t, func(home, state string) {
		write(t, filepath.Join(home, "Library", "LaunchAgents", "dev.bmcreations.loupe.plist"),
			"<string>/Users/me/old-checkout/loupe-supervisor.sh</string>\n")
	})
	in.refused(t)
	if !strings.Contains(in.out, "not loaded") {
		t.Errorf("refusal does not say the old plist is not loaded:\n%s", in.out)
	}
}

// Another loupe on the port (a Homebrew service here) is left running.
func TestAgentInstallLeavesAnotherListenerAlone(t *testing.T) {
	in := agentInstall(t, func(home, state string) {
		write(t, filepath.Join(state, "print-"+devLabel), "\tpid = 777\n")
		write(t, filepath.Join(state, "listeners"), "4242\n")
		write(t, filepath.Join(state, "ppid-4242"), "    1\n")
		write(t, filepath.Join(state, "comm-4242"), "/opt/homebrew/opt/loupe/bin/loupe\n")
	})
	in.refused(t)
	if !strings.Contains(in.out, "pid 4242") || !strings.Contains(in.out, "/opt/homebrew/opt/loupe/bin/loupe") {
		t.Errorf("refusal does not name the listener:\n%s", in.out)
	}
}

// The listener is this label's own loupe, a child of its supervisor: a
// reinstall replaces it, checking first, then building, then reloading.
func TestAgentInstallReplacesItsOwnAgent(t *testing.T) {
	in := agentInstall(t, func(home, state string) {
		write(t, filepath.Join(state, "print-"+devLabel), "\tpid = 777\n")
		write(t, filepath.Join(state, "listeners"), "778\n")
		write(t, filepath.Join(state, "ppid-778"), "  777\n")
	})
	if in.err != nil {
		t.Fatalf("agent-install: %v\n%s", in.err, in.out)
	}
	order := map[string]int{}
	for i, c := range in.calls(t) {
		for _, k := range []string{"print gui/501/dev.bmcreations.loupe ", "lsof", "go build", "bootout", "bootstrap"} {
			if _, seen := order[k]; !seen && strings.Contains(c+" ", k) {
				order[k] = i
			}
		}
	}
	steps := []string{"print gui/501/dev.bmcreations.loupe ", "lsof", "go build", "bootout", "bootstrap"}
	for i := 1; i < len(steps); i++ {
		a, okA := order[steps[i-1]]
		b, okB := order[steps[i]]
		if !okA || !okB || a >= b {
			t.Fatalf("calls %q: want %q before %q", in.calls(t), steps[i-1], steps[i])
		}
	}
	plist, err := os.ReadFile(filepath.Join(in.home, "Library", "LaunchAgents", devLabel+".plist"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plist), in.root+"/loupe-supervisor.sh") {
		t.Errorf("plist does not run this checkout's supervisor:\n%s", plist)
	}
}

// supervisor runs a copy of loupe-supervisor.sh beside a fake loupe that
// writes "<pid> <args>" to mark when it starts, until stop returns. The
// stubs log each call to state/calls. The returned stop sends TERM to the
// supervisor this test started, by its pid, and returns what it logged.
func supervisor(t *testing.T, listeners string, setup ...string) (root, mark, state string, stop func() string) {
	t.Helper()
	for _, tool := range []string{"bash", "shasum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	bin, state := stubs(t)
	if listeners != "" {
		write(t, filepath.Join(state, "listeners"), listeners)
	}
	root = filepath.Join(t.TempDir(), "checkout")
	mark = filepath.Join(t.TempDir(), "started")
	copyFile(t, "../loupe-supervisor.sh", filepath.Join(root, "loupe-supervisor.sh"), 0o755)
	write(t, filepath.Join(root, "loupe"), "#!/bin/bash\necho \"$$ $*\" > \"$MARK\"\ntrap 'exit 0' TERM\nwhile :; do sleep 0.05; done\n")
	if err := os.Chmod(filepath.Join(root, "loupe"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Placeholders: the supervisor only checks that they exist and are fresh.
	write(t, filepath.Join(root, "test.ts.net.crt"), "")
	write(t, filepath.Join(root, "test.ts.net.key"), "")

	var out bytes.Buffer
	cmd := exec.Command("bash", "-c", strings.Join(setup, "\n")+`
source "$1"`, "bash", filepath.Join(root, "loupe-supervisor.sh"))
	cmd.Env = env(bin, t.TempDir(), state, "LOUPE_TS_HOSTNAME=test.ts.net", "MARK="+mark)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stopped := false
	stop = func() string {
		if !stopped {
			stopped = true
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Error("supervisor ignored TERM")
			}
		}
		return out.String()
	}
	t.Cleanup(func() { stop() })
	return root, mark, state, stop
}

// A loupe the supervisor did not start holds the port: it starts nothing,
// stages nothing and keeps trying, logging the holder once.
func TestSupervisorDefersWhileAnotherLoupeHoldsThePort(t *testing.T) {
	root, mark, state, stop := supervisor(t, "4242\n")
	// A round of the port check is 30 polls of two lsof calls each. Wait for
	// more than two rounds, so the supervisor has given up once and tried
	// again, rather than for a fixed time a loaded machine may not cover.
	const twoRounds = 2 * 30 * 2
	deadline := time.Now().Add(30 * time.Second)
	for lsofCalls(t, state) <= twoRounds {
		if _, err := os.Stat(mark); err == nil {
			break // loupe started: reported below
		}
		if time.Now().After(deadline) {
			t.Fatalf("the port check ran lsof %d times in 30s; want more than %d:\n%s", lsofCalls(t, state), twoRounds, stop())
		}
		time.Sleep(20 * time.Millisecond)
	}
	log := stop()
	if _, err := os.Stat(mark); err == nil {
		t.Fatalf("loupe started while the port was held:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(root, ".run")); err == nil {
		t.Errorf("the supervisor staged a copy while the port was held")
	}
	if n := strings.Count(log, "held by pid(s): 4242"); n != 1 {
		t.Errorf("logged the holder %d times; want once:\n%s", n, log)
	}
	if strings.Contains(log, "starting ") {
		t.Errorf("the supervisor tried to start loupe:\n%s", log)
	}
}

// The control: with the port free the same supervisor starts loupe on it.
func TestSupervisorStartsWhenThePortIsFree(t *testing.T) {
	_, mark, _, stop := supervisor(t, "")
	deadline := time.Now().Add(10 * time.Second)
	var started []byte
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(mark); err == nil && len(b) > 0 {
			started = b
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	log := stop()
	if started == nil {
		t.Fatalf("loupe did not start with the port free:\n%s", log)
	}
	pidStr, args, _ := strings.Cut(strings.TrimSpace(string(started)), " ")
	if !strings.Contains(args, "-addr :18456") {
		t.Errorf("loupe started with %q; want -addr :18456", args)
	}
	// The supervisor stops its child on TERM. Should it not have, stop that
	// one process: the fake wrote its own pid, so it is this test's.
	if pid, err := strconv.Atoi(pidStr); err == nil && syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("the supervisor left its child running after TERM:\n%s", log)
	}
}

// lsofCalls counts the lsof calls the stubs have logged so far.
func lsofCalls(t *testing.T, state string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "calls"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "lsof ") {
			n++
		}
	}
	return n
}

// Replace loupe with identical bytes on the second poll, and fail that poll's
// hash. The third poll should hash it again, no later one should, and the
// child should stay up.
func TestSupervisorHashesOnlyWhenTheFileChanges(t *testing.T) {
	_, _, state, stop := supervisor(t, "", `
poll=0
sleep() {
  if [ "$1" = "$POLL" ]; then
    poll=$((poll+1))
    if [ "$poll" = 2 ]; then cp loupe new && mv new loupe; fi
    if [ "$poll" = 5 ]; then touch "$STUB/done"; fi
  fi
  command sleep "$1"
}
shasum() {
  echo "$poll" >> "$STUB/hashes"
  if [ "$poll" = 2 ]; then return 1; fi
  command shasum "$@"
}`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(state, "done")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervisor did not finish polling:\n%s", stop())
		}
		time.Sleep(20 * time.Millisecond)
	}
	log := stop()
	hashes, err := os.ReadFile(filepath.Join(state, "hashes"))
	if err != nil {
		t.Fatal(err)
	}
	if string(hashes) != "0\n0\n2\n3\n" || strings.Count(log, "starting ") != 1 {
		t.Errorf("hashes at polls %q, want two at startup, one at poll 2 and one at poll 3 with no restart:\n%s", hashes, log)
	}
}

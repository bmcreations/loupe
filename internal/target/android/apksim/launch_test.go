//go:build !windows

package apksim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// amReply answers `am start -n <component>` the way am does, naming the
// component, and every other command with an empty OK.
func amReply(_ int, cmd string) string {
	if c, ok := strings.CutPrefix(cmd, "am start -n "); ok {
		return okReply("Starting: Intent { cmp=" + c + " }\n")
	}
	return okReply("")
}

// engineIsUp marks a's engine as accepting on its control socket.
func engineIsUp(a *Target) {
	a.proc.mu.Lock()
	a.proc.run.engineAt = time.Now()
	a.proc.mu.Unlock()
}

// amStarts is the `adb shell am start` calls the fake adb has logged.
func amStarts(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, " shell am start ") {
			out = append(out, line)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func shortLaunchControlWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := apksimLaunchControlWait
	apksimLaunchControlWait = d
	t.Cleanup(func() { apksimLaunchControlWait = old })
}

type launchOutcome struct {
	res *target.LaunchResult
	err error
}

func launchAsync(a *Target, app, activity string) chan launchOutcome {
	done := make(chan launchOutcome, 1)
	go func() {
		res, err := a.Launch(context.Background(), app, activity)
		done <- launchOutcome{res, err}
	}()
	return done
}

func (o launchOutcome) check(t *testing.T, want string) {
	t.Helper()
	if o.err != nil || o.res.Activity != want {
		t.Fatalf("Launch = %+v, %v, want %s", o.res, o.err, want)
	}
}

// TestAPKSimRepeatLaunchUsesControl is a launch while the engine runs. adbd
// relays `am start` to the engine over control.sock, which loupe holds, so
// an adb launch would wait behind loupe and then start a second engine. The
// launch goes over loupe's own connection and adb is not called.
func TestAPKSimRepeatLaunchUsesControl(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Still }\n", 0)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	res, err := a.Launch(context.Background(), "com.example", ".Still")
	launchOutcome{res, err}.check(t, "com.example/.Still")
	if got, want := srv.commands(), []string{"am start -n com.example/.Still"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("control commands = %q, want %q", got, want)
	}
	if got := amStarts(t, log); len(got) != 0 {
		t.Fatalf("adb am start = %q, want none while an engine runs", got)
	}
}

// TestAPKSimControlLaunchFailures: a launch over control that fails is
// reported from the engine's answer and is never tried again through adb.
func TestAPKSimControlLaunchFailures(t *testing.T) {
	const missing = "Starting: Intent { cmp=com.example/.Nope }\nError type 3\n" +
		"Error: Activity class {com.example/com.example.Nope} does not exist.\n"
	for _, tc := range []struct {
		name  string
		reply string // the engine's answer to am start; "" never answers
		is    error
	}{
		{"missing activity in the payload", okReply(missing), android.ErrNoSuchActivity},
		{"missing activity in the status line", "ERR 1 Error: Activity class {com.example/com.example.Nope} does not exist.\n", android.ErrNoSuchActivity},
		{"refused with no am text", "ERR 3 not running\n", nil},
		{"nothing printed", okReply(""), nil},
		{"another activity started", okReply("Starting: Intent { cmp=com.example/.Other }\n"), nil},
		{"no answer", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortControlTimeout(t)
			a, srv := newTestAPKSim(t, func(_ int, cmd string) string {
				if strings.HasPrefix(cmd, "am start ") {
					return tc.reply
				}
				return okReply("")
			})
			log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Nope }\n", 0)
			apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
			engineIsUp(a)

			res, err := a.Launch(context.Background(), "com.example", ".Nope")
			if err == nil {
				t.Fatalf("Launch = %+v, want an error", res)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("Launch err = %v, want %v", err, tc.is)
			}
			if errors.Is(err, target.ErrNoControl) {
				t.Fatalf("Launch err = %v: a failed launch is not an unsupported one", err)
			}
			sent := 0
			for _, cmd := range srv.commands() {
				if strings.HasPrefix(cmd, "am start ") {
					sent++
				}
			}
			if sent != 1 {
				t.Fatalf("am start went over control %d times, want once: %q", sent, srv.commands())
			}
			if got := amStarts(t, log); len(got) != 0 {
				t.Fatalf("adb am start = %q, want none after a control failure", got)
			}
		})
	}
}

// TestAPKSimControlLaunchWithoutSocket: the engine runs but nothing accepts
// on its socket any more. The launch fails; adb would start a second engine.
func TestAPKSimControlLaunchWithoutSocket(t *testing.T) {
	a, _ := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Still }\n", 0)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)
	gone := NewControl(filepath.Join(t.TempDir(), "control.sock"), nil)
	t.Cleanup(func() { gone.Close() })
	a.ctl = func() (*Control, error) { return gone, nil }

	if res, err := a.Launch(context.Background(), "com.example", ".Still"); err == nil {
		t.Fatalf("Launch = %+v, want an error", res)
	}
	if got := amStarts(t, log); len(got) != 0 {
		t.Fatalf("adb am start = %q, want none", got)
	}
}

// TestAPKSimConcurrentFirstLaunches: two launches arrive on an idle
// simulator. Only one may go through adb, because each adb launch that finds
// no engine starts one. The second waits for the first and then finds the
// engine, so it goes over control.
func TestAPKSimConcurrentFirstLaunches(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Anim }\n", 0)
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("FAKE_AM_GATE", gate)
	// The engine starts with the first adb launch.
	apksimEngineTable(t, a, func() ([]int, error) {
		if len(amStarts(t, log)) > 0 {
			return []int{4242}, nil
		}
		return nil, nil
	})

	first := launchAsync(a, "com.example", ".Anim")
	waitFor(t, "the first adb am start", func() bool { return len(amStarts(t, log)) == 1 })
	second := launchAsync(a, "com.example", ".Still")
	select {
	case o := <-second:
		t.Fatalf("the second launch returned %+v, %v while the first was still starting the engine", o.res, o.err)
	case <-time.After(150 * time.Millisecond):
	}
	if got := srv.commands(); len(got) != 0 {
		t.Fatalf("control commands = %q while adb was starting the engine, want none", got)
	}
	engineIsUp(a)
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	(<-first).check(t, "com.example/.Anim")
	(<-second).check(t, "com.example/.Still")
	if got := amStarts(t, log); len(got) != 1 {
		t.Fatalf("adb am start ran %d times, want once: %q", len(got), got)
	}
	if got, want := srv.commands(), []string{"am start -n com.example/.Still"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("control commands = %q, want %q", got, want)
	}
}

// TestAPKSimLaunchWaitsForControl: the engine's process exists but its
// socket does not accept yet. The launch waits for it instead of going to
// adb, and is refused if the socket never comes up.
func TestAPKSimLaunchWaitsForControl(t *testing.T) {
	t.Run("the socket comes up", func(t *testing.T) {
		a, srv := newTestAPKSim(t, amReply)
		log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Still }\n", 0)
		apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })

		done := launchAsync(a, "com.example", ".Still")
		select {
		case o := <-done:
			t.Fatalf("Launch returned %+v, %v before the engine's socket was up", o.res, o.err)
		case <-time.After(150 * time.Millisecond):
		}
		if got := srv.commands(); len(got) != 0 {
			t.Fatalf("control commands = %q before the socket was up, want none", got)
		}
		engineIsUp(a)
		(<-done).check(t, "com.example/.Still")
		if got := amStarts(t, log); len(got) != 0 {
			t.Fatalf("adb am start = %q, want none", got)
		}
	})
	t.Run("the socket never comes up", func(t *testing.T) {
		shortLaunchControlWait(t, 100*time.Millisecond)
		a, srv := newTestAPKSim(t, amReply)
		log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Still }\n", 0)
		apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })

		res, err := a.Launch(context.Background(), "com.example", ".Still")
		if !errors.Is(err, ErrLaunchRefused) || !errors.Is(err, target.ErrNoControl) {
			t.Fatalf("Launch = %+v, %v, want a refusal the API answers with 501", res, err)
		}
		if got := srv.commands(); len(got) != 0 {
			t.Fatalf("control commands = %q, want none", got)
		}
		if got := amStarts(t, log); len(got) != 0 {
			t.Fatalf("adb am start = %q, want none", got)
		}
	})
}

// TestAPKSimLaunchNoAdbRetry: an adb launch that failed without am refusing it
// may still start an engine, and no engine shows yet. A second adb launch
// would start another, so launches are refused until the simulator boots
// again.
func TestAPKSimLaunchNoAdbRetry(t *testing.T) {
	sim := Simulator{Name: "pixel", Profile: "phone"}
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, a *Target) error
	}{
		{"adb failed with no output", func(t *testing.T, a *Target) error {
			_, err := a.Launch(context.Background(), "com.example", ".Main")
			return err
		}},
		{"the caller left", func(t *testing.T, a *Target) error {
			t.Setenv("FAKE_AM_GATE", filepath.Join(t.TempDir(), "never"))
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := a.Launch(ctx, "com.example", ".Main")
			t.Setenv("FAKE_AM_GATE", "")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, srv := newTestAPKSim(t, amReply)
			log := withFakeADB(t, a, "", 1)
			if err := tc.lose(t, a); err == nil || errors.Is(err, target.ErrNoControl) {
				t.Fatalf("the lost launch = %v, want a plain failure", err)
			}

			t.Setenv("FAKE_AM_OUT", "Starting: Intent { cmp=com.example/.Main }\n")
			t.Setenv("FAKE_AM_EXIT", "0")
			res, err := a.Launch(context.Background(), "com.example", ".Main")
			if !errors.Is(err, ErrLaunchRefused) || !errors.Is(err, target.ErrNoControl) {
				t.Fatalf("the launch after it = %+v, %v, want a refusal the API answers with 501", res, err)
			}
			if !strings.Contains(err.Error(), "booting it again") {
				t.Fatalf("refusal %q does not say how to recover", err)
			}
			// A rescan can build a second target for the same simulator.
			other := NewTarget(a.rt, sim)
			if _, err := other.Launch(context.Background(), "com.example", ".Main"); !errors.Is(err, ErrLaunchRefused) {
				t.Fatalf("the launch through another target = %v, want the same refusal", err)
			}
			if got := amStarts(t, log); len(got) != 1 {
				t.Fatalf("adb am start ran %d times, want once: %q", len(got), got)
			}
			if got := srv.commands(); len(got) != 0 {
				t.Fatalf("control commands = %q, want none", got)
			}

			// A new boot is a new run: nothing of the old launch is left.
			a.proc.mu.Lock()
			a.proc.run = &apksimRun{listening: true, port: 5600, packDir: "/packs/1"}
			a.proc.mu.Unlock()
			a.proc.SyncSerial(android.DeviceInfo{Serial: "emulator-5600", State: "device"}, true)
			res, err = a.Launch(context.Background(), "com.example", ".Main")
			launchOutcome{res, err}.check(t, "com.example/.Main")
			if got := amStarts(t, log); len(got) != 2 {
				t.Fatalf("adb am start ran %d times after the reboot, want twice: %q", len(got), got)
			}
		})
	}

	// am's Error line is its answer, so the launch is over and started
	// nothing more, whatever adb's exit says.
	for _, exit := range []int{1, 0} {
		t.Run("am refused the activity, exit "+strconv.Itoa(exit), func(t *testing.T) {
			a, _ := newTestAPKSim(t, amReply)
			log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Nope }\nError type 3\n"+
				"Error: Activity class {com.example/com.example.Nope} does not exist.\n", exit)
			for i := 1; i <= 2; i++ {
				if _, err := a.Launch(context.Background(), "com.example", ".Nope"); !errors.Is(err, android.ErrNoSuchActivity) {
					t.Fatalf("launch %d = %v, want ErrNoSuchActivity", i, err)
				}
			}
			if got := amStarts(t, log); len(got) != 2 {
				t.Fatalf("adb am start ran %d times, want twice: %q", len(got), got)
			}
		})
	}
}

// TestAPKSimAmbiguousFirstLaunch: an adb launch that printed no answer, or
// only the Starting line before adb failed, may still be starting the
// engine. A launch queued behind it finds no engine yet and is refused
// instead of going to adb; once the engine shows, launches go over control.
func TestAPKSimAmbiguousFirstLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		exit      int
	}{
		{"exit 0 with no output", "", 0},
		{"Starting line, then adb failed", "Starting: Intent { cmp=com.example/.Main }\n", 1},
		{"part of the Starting line, then adb failed", "Starting: Intent {", 255},
		// Only an Error line is taken as am's refusal. An exception after
		// the Starting line is not known to end what adbd started.
		{"Starting line, then an exception", "Starting: Intent { cmp=com.example/.Main }\n" +
			"java.lang.SecurityException: Permission Denial: starting Intent\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, srv := newTestAPKSim(t, amReply)
			log := withFakeADB(t, a, tc.out, tc.exit)
			gate := filepath.Join(t.TempDir(), "gate")
			t.Setenv("FAKE_AM_GATE", gate)
			var mu sync.Mutex
			engines := []int(nil)
			apksimEngineTable(t, a, func() ([]int, error) {
				mu.Lock()
				defer mu.Unlock()
				return engines, nil
			})

			first := launchAsync(a, "com.example", ".Main")
			waitFor(t, "the first adb am start", func() bool { return len(amStarts(t, log)) == 1 })
			queued := launchAsync(a, "com.example", ".Still")
			if err := os.WriteFile(gate, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if o := <-first; o.err == nil || errors.Is(o.err, target.ErrNoControl) {
				t.Fatalf("the ambiguous launch = %+v, %v, want a plain failure", o.res, o.err)
			}
			if o := <-queued; !errors.Is(o.err, ErrLaunchRefused) || !errors.Is(o.err, target.ErrNoControl) {
				t.Fatalf("the queued launch = %+v, %v, want a refusal the API answers with 501", o.res, o.err)
			}
			if got := amStarts(t, log); len(got) != 1 {
				t.Fatalf("adb am start ran %d times, want once: %q", len(got), got)
			}

			// The engine the first launch started shows late.
			mu.Lock()
			engines = []int{4242}
			mu.Unlock()
			engineIsUp(a)
			res, err := a.Launch(context.Background(), "com.example", ".Still")
			launchOutcome{res, err}.check(t, "com.example/.Still")
			if got := amStarts(t, log); len(got) != 1 {
				t.Fatalf("adb am start ran %d times after the engine showed, want once: %q", len(got), got)
			}
			if got, want := srv.commands(), []string{"am start -n com.example/.Still"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("control commands = %q, want %q", got, want)
			}
		})
	}
}

// TestAPKSimLostLaunchEndsWithItsEngine: once the engine shows, the lost adb
// launch has started what it was going to start. Launches go over control,
// and after that engine is gone a first launch through adb is safe again.
func TestAPKSimLostLaunchEndsWithItsEngine(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "", 1)
	engines := []int(nil)
	apksimEngineTable(t, a, func() ([]int, error) { return engines, nil })
	if _, err := a.Launch(context.Background(), "com.example", ".Main"); err == nil {
		t.Fatal("the lost launch succeeded")
	}
	if _, err := a.Launch(context.Background(), "com.example", ".Main"); !errors.Is(err, ErrLaunchRefused) {
		t.Fatalf("the launch before the engine shows = %v, want a refusal", err)
	}

	engines = []int{4242}
	engineIsUp(a)
	res, err := a.Launch(context.Background(), "com.example", ".Main")
	launchOutcome{res, err}.check(t, "com.example/.Main")
	if got, want := srv.commands(), []string{"am start -n com.example/.Main"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("control commands = %q, want %q", got, want)
	}

	engines = nil
	t.Setenv("FAKE_AM_OUT", "Starting: Intent { cmp=com.example/.Main }\n")
	t.Setenv("FAKE_AM_EXIT", "0")
	res, err = a.Launch(context.Background(), "com.example", ".Main")
	launchOutcome{res, err}.check(t, "com.example/.Main")
	if got := amStarts(t, log); len(got) != 2 {
		t.Fatalf("adb am start ran %d times, want twice: %q", len(got), got)
	}
}

// TestAPKSimFirstLaunchEndsWithAdbd: the adb launch holds the control
// connection's turn, and a stop closes that connection, so the launch ends
// when the simulator's adbd does.
func TestAPKSimFirstLaunchEndsWithAdbd(t *testing.T) {
	a, _ := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Main }\n", 0)
	t.Setenv("FAKE_AM_GATE", filepath.Join(t.TempDir(), "never"))
	gone := make(chan struct{})
	a.proc.mu.Lock()
	a.proc.run.done = gone
	a.proc.mu.Unlock()
	ctl, err := a.ctl()
	if err != nil {
		t.Fatal(err)
	}

	launch := launchAsync(a, "com.example", ".Main")
	waitFor(t, "the adb am start", func() bool { return len(amStarts(t, log)) == 1 })
	close(gone)
	closed := make(chan struct{})
	go func() {
		ctl.Close()
		close(closed)
	}()
	select {
	case o := <-launch:
		if o.err == nil {
			t.Fatalf("Launch = %+v, want an error after adbd went away", o.res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the adb launch outlived the simulator's adbd")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the control connection still waits for the launch")
	}
}

// TestAPKSimLaunchRefusesTwoEngines: with two engines the one on the socket
// and the one on the screen may differ, so nothing is launched.
func TestAPKSimLaunchRefusesTwoEngines(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Main }\n", 0)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242, 4243}, nil })
	engineIsUp(a)

	res, err := a.Launch(context.Background(), "com.example", ".Main")
	if !errors.Is(err, ErrLaunchRefused) || !errors.Is(err, target.ErrNoControl) {
		t.Fatalf("Launch = %+v, %v, want a refusal the API answers with 501", res, err)
	}
	if !strings.Contains(err.Error(), "2 engines") {
		t.Fatalf("refusal %q does not name the engines", err)
	}
	if got := srv.commands(); len(got) != 0 {
		t.Fatalf("control commands = %q, want none", got)
	}
	if got := amStarts(t, log); len(got) != 0 {
		t.Fatalf("adb am start = %q, want none", got)
	}
}

// TestAPKSimLaunchNeedsTheProcessTable: without the process table loupe
// cannot tell an idle simulator from a running engine, so it launches
// nothing.
func TestAPKSimLaunchNeedsTheProcessTable(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Main }\n", 0)
	apksimEngineTable(t, a, func() ([]int, error) { return nil, errors.New("ps: exit status 1") })

	res, err := a.Launch(context.Background(), "com.example", ".Main")
	if err == nil || errors.Is(err, target.ErrNoControl) {
		t.Fatalf("Launch = %+v, %v, want a plain failure", res, err)
	}
	if got := srv.commands(); len(got) != 0 {
		t.Fatalf("control commands = %q, want none", got)
	}
	if got := amStarts(t, log); len(got) != 0 {
		t.Fatalf("adb am start = %q, want none", got)
	}
}

// TestAPKSimFirstLaunchKeepsControlFree: while adb starts the engine, adbd
// sends it two requests over control.sock. A request of loupe's that took
// the socket between them would hold it, so loupe's requests wait until the
// launch is over.
func TestAPKSimFirstLaunchKeepsControlFree(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	log := withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Main }\n", 0)
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("FAKE_AM_GATE", gate)
	ctl, err := a.ctl()
	if err != nil {
		t.Fatal(err)
	}

	launch := launchAsync(a, "com.example", ".Main")
	waitFor(t, "the adb am start", func() bool { return len(amStarts(t, log)) == 1 })
	ping := make(chan error, 1)
	go func() {
		_, err := ctl.Do(context.Background(), "ping")
		ping <- err
	}()
	select {
	case err := <-ping:
		t.Fatalf("ping returned %v while adb was starting the engine", err)
	case <-time.After(150 * time.Millisecond):
	}
	if got := srv.commands(); len(got) != 0 {
		t.Fatalf("control commands = %q while adb was starting the engine, want none", got)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	(<-launch).check(t, "com.example/.Main")
	if err := <-ping; err != nil {
		t.Fatalf("ping after the launch = %v", err)
	}
	if got, want := srv.commands(), []string{"ping"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("control commands = %q, want %q", got, want)
	}
}

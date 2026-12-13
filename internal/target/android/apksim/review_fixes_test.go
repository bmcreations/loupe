//go:build !windows

package apksim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// A blocking foreground reply stands in for `windows` waiting behind a first
// adb launch, which holds the control turn while the engine starts. Opening
// an idle stream must not ask it, whether the first look finds no ring or a
// ring with no frame yet.
func TestApksimOpenIdleDoesNotWaitForForeground(t *testing.T) {
	for _, health := range []string{"no_ring", "no_frames"} {
		t.Run(health, func(t *testing.T) {
			_, v, cfg := newApksimVideoTest(t)
			t.Setenv("LOUPE_APKSIM_FAKE_CAPS", apksimIdleCaps)
			// The frame after the first look lets attach finish, so it is
			// gone before the test's globals are put back.
			t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", health+",frames:1080x2400")
			up := time.Now()
			cfg.EngineUp = func() time.Time { return up }
			release := make(chan struct{})
			var releaseOnce sync.Once
			free := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(free)
			cfg.Foreground = func() bool { <-release; return false }
			attached := make(chan struct{})
			cfg.BeforeAttach = func(_ context.Context, send func()) { send(); close(attached) }

			type opened struct {
				s   *VideoStream
				err error
			}
			done := make(chan opened, 1)
			go func() {
				s, err := v.OpenStream(context.Background(), cfg, target.Options{})
				done <- opened{s, err}
			}()
			var o opened
			select {
			case o = <-done:
			case <-time.After(5 * time.Second):
				free()
				<-done
				t.Fatal("OpenStream waited on the foreground query")
			}
			if o.err != nil {
				t.Fatalf("OpenStream = %v", o.err)
			}
			defer o.s.Close()
			free()
			select {
			case <-attached:
			case <-time.After(5 * time.Second):
				t.Fatal("the idle stream never attached")
			}
		})
	}
}

// A poll whose client gave up while it waited behind another request leaves
// the line: it returns at once, says nothing was sent, and the engine never
// sees it.
func TestApksimControlDetachedLeavesTheQueue(t *testing.T) {
	srv := newCtlServer(t, func(_ int, cmd string) string { return okReply("re:" + cmd) })
	c := NewControl(srv.path, nil)
	defer c.Close()
	release, err := c.Hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.DoDetached(ctx, "windows")
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !notSent(err) {
			t.Fatalf("DoDetached = %v, want an unsent context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		release()
		<-done
		t.Fatal("DoDetached stayed queued after its context ended")
	}
	release()
	if _, err := c.Do(context.Background(), "ping"); err != nil {
		t.Fatal(err)
	}
	if got := srv.commands(); len(got) != 1 || got[0] != "ping" {
		t.Errorf("engine saw %q, want only ping", got)
	}
}

// Once sent, DoDetached reads the reply to its end even when its caller
// leaves, so the shared connection is not dropped.
func TestApksimControlDetachedFinishesASentRequest(t *testing.T) {
	srv := newCtlServer(t, func(_ int, cmd string) string {
		time.Sleep(100 * time.Millisecond)
		return okReply("re:" + cmd)
	})
	c := NewControl(srv.path, nil)
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	got, err := c.DoDetached(ctx, "windows")
	if err != nil || string(got) != "re:windows" {
		t.Fatalf("DoDetached = %q, %v", got, err)
	}
	if n := srv.conns.Load(); n != 1 {
		t.Errorf("dialed %d times, want 1", n)
	}
}

// ForegroundApp polls that a client dropped while a launch held the control
// turn leave the queue instead of waiting for the turn.
func TestForegroundAppCancelledWhileQueued(t *testing.T) {
	a, srv := newTestAPKSim(t, windowsReply(`{"windows":[{"activity":"com.example/.Main","shown":true}]}`))
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)
	ctl, err := a.ctl()
	if err != nil {
		t.Fatal(err)
	}
	release, err := ctl.Hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.ForegroundApp(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ForegroundApp = %v, want the request's deadline", err)
		}
	case <-time.After(time.Second):
		release()
		<-done
		t.Fatal("ForegroundApp stayed queued behind a held turn after its request ended")
	}
	release()
	if _, err := a.ForegroundApp(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(srv.commands(), "\n"), "windows"); n != 1 {
		t.Errorf("windows sent %d times, want only the poll that waited: %q", n, srv.commands())
	}
}

// A launch that is known not to have started gives back the app /api/app
// falls back on: am refusing it, or its caller leaving while it waited in
// line. One that went out and got no answer may have started, so it stays.
func TestApksimFailedLaunchKeepsTheLastApp(t *testing.T) {
	shortControlTimeout(t)
	const refused = "Starting: Intent { cmp=com.example/.Nope }\nError type 3\n" +
		"Error: Activity class {com.example/com.example.Nope} does not exist.\n"
	a, _ := newTestAPKSim(t, func(_ int, cmd string) string {
		switch cmd {
		case "windows":
			return okReply(`{"windows":[]}`)
		case "am start -n com.example/.Nope":
			return okReply(refused)
		case "am start -n com.example/.Status":
			return "ERR 1 Error: Activity class {com.example/com.example.Status} does not exist.\n"
		case "am start -n com.example/.Hang":
			return ""
		}
		return amReply(0, cmd)
	})
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)
	fg := func() string {
		t.Helper()
		app, err := a.ForegroundApp(context.Background())
		if err != nil {
			t.Fatalf("ForegroundApp: %v", err)
		}
		return app.Package + "/" + app.Activity
	}

	if _, err := a.Launch(context.Background(), "com.example", ".Main"); err != nil {
		t.Fatal(err)
	}
	for _, act := range []string{".Nope", ".Status"} {
		if _, err := a.Launch(context.Background(), "com.example", act); err == nil {
			t.Fatalf("launch of %s worked", act)
		}
		if got := fg(); got != "com.example/.Main" {
			t.Errorf("after am refused %s, app = %s, want com.example/.Main", act, got)
		}
	}

	// Cancelled while another request holds the turn: never sent.
	ctl, err := a.ctl()
	if err != nil {
		t.Fatal(err)
	}
	release, err := ctl.Hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err = a.Launch(ctx, "com.example", ".Queued")
	cancel()
	release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued launch = %v, want its deadline", err)
	}
	if got := fg(); got != "com.example/.Main" {
		t.Errorf("after a launch cancelled in line, app = %s, want com.example/.Main", got)
	}

	// Sent with no answer: it may have started, so it is kept.
	if _, err := a.Launch(context.Background(), "com.example", ".Hang"); err == nil {
		t.Fatal("unanswered launch worked")
	}
	if got := fg(); got != "com.example/.Hang" {
		t.Errorf("after an unanswered launch, app = %s, want com.example/.Hang", got)
	}
}

// The adb route gives the record back when am refuses the launch.
func TestApksimRefusedADBLaunchKeepsTheLastApp(t *testing.T) {
	a, _ := newTestAPKSim(t, okAll)
	withFakeADB(t, a, "Starting: Intent { cmp=com.example/.Nope }\nError type 3\nError: Activity class {com.example/com.example.Nope} does not exist.\n", 0)
	apksimEngineTable(t, a, func() ([]int, error) { return nil, nil })
	st := apksimLaunchStateOf(a.proc)
	run := a.proc.current()
	st.send(run, "com.example/.Main")
	if _, err := a.Launch(context.Background(), "com.example", ".Nope"); err == nil {
		t.Fatal("refused adb launch worked")
	}
	if got := st.lastSent(run); got != "com.example/.Main" {
		t.Errorf("last sent = %q, want com.example/.Main", got)
	}
	if st.lostRun() == run {
		t.Error("a refused launch was counted as lost")
	}
}

// Launchable agrees with what a package-only launch accepts: a launcher
// activity that is not a class name lists as not launchable, and launching
// it is refused before anything is sent.
func TestInstalledAppsLaunchableMatchesLaunch(t *testing.T) {
	a, srv := newTestAPKSim(t, amReply)
	withPackages(t, a, `{"packages":[
	 {"packageName":"com.example.bad","activities":[{"name":"not a class; rm","main":true,"launcher":true}]},
	 {"packageName":"com.example.good","activities":[{"name":"com.example.good.Main","main":true,"launcher":true}]}]}`)
	apksimEngineTable(t, a, func() ([]int, error) { return []int{4242}, nil })
	engineIsUp(a)

	apps, err := a.InstalledApps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	launchable := map[string]bool{}
	for _, app := range apps {
		launchable[app.Package] = app.Launchable
	}
	for _, pkg := range []string{"com.example.bad", "com.example.good"} {
		_, err := a.Launch(context.Background(), pkg, "")
		if launchable[pkg] != (err == nil) {
			t.Errorf("%s: Launchable = %v, launch err = %v", pkg, launchable[pkg], err)
		}
	}
	for _, cmd := range srv.commands() {
		if strings.Contains(cmd, "not a class") {
			t.Errorf("sent %q", cmd)
		}
	}
}

// A stream that finishes opening while teardown runs is closed, not
// published after teardown took the run's stream: that would leave its
// helper and health loop running after the simulator stopped.
func TestApksimOpenVideoDuringTeardownIsNotPublished(t *testing.T) {
	e := newApksimTestEnv(t, "listen")
	p := e.rt.Process("phone")
	if err := p.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, e.f.cliRecord(t).PID)
	// Boot's load check, which runs on after Boot returns, reads the same
	// list: let it see its frame, then start the list again for the open.
	apksimWaitFor(t, func() bool { return e.f.count("enc.log", "health ") > 0 })
	t.Setenv("LOUPE_APKSIM_FAKE_HEALTH", "no_frames,frames:1080x2400")
	if err := os.WriteFile(filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), "health.n"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The open waits in its foreground query, the second -health's.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	foreground := func() bool {
		once.Do(func() { close(entered); <-release })
		return false
	}
	type opened struct {
		s   *VideoStream
		err error
	}
	openDone := make(chan opened, 1)
	go func() {
		s, err := p.OpenVideo(context.Background(), target.Options{}, foreground)
		openDone <- opened{s, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatalf("OpenVideo never asked the foreground; enc.log:\n%s", strings.Join(e.f.lines("enc.log"), "\n"))
	}

	// Teardown starts and holds in the ring's removal, with the run still
	// published.
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("LOUPE_APKSIM_FAKE_REMOVE_GATE", gate)
	removes := e.f.count("enc.log", "remove ") // Boot's
	stopDone := make(chan error, 1)
	go func() { stopDone <- p.Stop(context.Background()) }()
	apksimWaitFor(t, func() bool { return e.f.count("enc.log", "remove ") > removes })

	close(release)
	var o opened
	select {
	case o = <-openDone:
	case <-time.After(5 * time.Second):
		t.Fatal("OpenVideo did not return")
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-stopDone; err != nil {
		t.Fatal(err)
	}
	if o.err == nil {
		o.s.Close()
		t.Fatal("OpenVideo published a stream after teardown began")
	}
	if !errors.Is(o.err, ErrNotRunning) {
		t.Errorf("OpenVideo = %v, want ErrNotRunning", o.err)
	}
}

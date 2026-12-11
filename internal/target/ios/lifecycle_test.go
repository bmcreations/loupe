package ios

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSimulatorStopTreatsAlreadyShutDownAsDone(t *testing.T) {
	var calls []string
	simctl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "shutdown" {
			return []byte("Unable to shutdown device in current state: Shutdown"), errExit
		}
		return nil, nil
	}
	t.Cleanup(func() { simctl = defaultSimctl })

	s := NewSimulator(SimInfo{UDID: "U1", Name: "swipe", State: "Booted"}, "")
	s.booted.Store(true)
	if err := s.Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ";"); got != "shutdown U1;delete U1" {
		t.Errorf("calls = %q", got)
	}
	if !s.BootsOnOpen() {
		t.Error("still booted after Stop")
	}
}

var errExit = errors.New("exit status 1")

func TestSimulatorClosesInputHelperWhenShutdownIsSeen(t *testing.T) {
	bin, _, launches := fakeSimcapStale(t, 0)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"}, bin)
	in := s.input()
	defer in.close()
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	if n := launchCount(t, launches); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}

	s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"})

	deadline := time.Now().Add(5 * time.Second)
	for {
		in.mu.Lock()
		gone := in.proc == nil
		in.mu.Unlock()
		if gone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the input helper is still running after the shutdown was seen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSimulatorBootedHereDropsTheOldInputHelper(t *testing.T) {
	bin, _, launches := fakeSimcapStale(t, 1)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, bin)
	in := s.input()
	defer in.close()
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	if n := launchCount(t, launches); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}

	s.bootedHere()

	in.mu.Lock()
	running := in.proc != nil
	in.mu.Unlock()
	if running {
		t.Fatal("the helper from before the boot is still running")
	}
	if !s.booted.Load() {
		t.Fatal("bootedHere did not mark the simulator booted")
	}
	if out, err := in.do(t.Context(), 0, "size"); err != nil || out != "1206 2622" {
		t.Fatalf("size = %q, %v; want a fresh helper's answer", out, err)
	}
	if n := launchCount(t, launches); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}

// fakeBoot stands in for simctl in the boot tests. `list` answers the next
// state in states (the last one repeats), `spawn` answers the Device Hub flag
// as clear, and everything else succeeds. onBoot runs when `boot` is called.
type fakeBoot struct {
	mu     sync.Mutex
	calls  []string
	states []string
	nlist  int
	onBoot func()
	// listOut overrides the JSON around a state; listErr fails every list.
	listOut func(state string) string
	listErr error
	// hook runs before each call is recorded, without the lock held, so a test
	// can block a call or change the simulator while it is in flight.
	hook func(verb string)
	// ctxHook runs after hook with the call's context and arguments; an error
	// it returns is the call's.
	ctxHook func(ctx context.Context, args []string) error
}

func listJSON(state string) string {
	return `{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[` +
		`{"udid":"U0","state":"Shutdown"},{"udid":"U1","state":"` + state + `"}]}}`
}

func installFakeBoot(t *testing.T, states ...string) *fakeBoot {
	t.Helper()
	f := &fakeBoot{states: states}
	simctl = func(ctx context.Context, args ...string) ([]byte, error) {
		if f.hook != nil {
			f.hook(args[0])
		}
		if f.ctxHook != nil {
			if err := f.ctxHook(ctx, args); err != nil {
				f.mu.Lock()
				f.calls = append(f.calls, strings.Join(args, " "))
				f.mu.Unlock()
				return nil, err
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, strings.Join(args, " "))
		defer f.mu.Unlock()
		switch args[0] {
		case "list":
			if f.listErr != nil {
				return nil, f.listErr
			}
			state := f.states[min(f.nlist, len(f.states)-1)]
			f.nlist++
			if f.listOut != nil {
				return []byte(f.listOut(state)), nil
			}
			return []byte(listJSON(state)), nil
		case "boot":
			if f.onBoot != nil {
				f.mu.Unlock()
				f.onBoot()
				f.mu.Lock()
			}
		case "spawn":
			return []byte(hubFlag + " 0\n"), nil
		}
		return nil, nil
	}
	t.Cleanup(func() { simctl = defaultSimctl })
	return f
}

func (f *fakeBoot) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// verbs is the first word of each call, without the reclaim's `spawn`.
func (f *fakeBoot) verbs() []string {
	var v []string
	for _, c := range f.all() {
		if w, _, _ := strings.Cut(c, " "); w != "spawn" {
			v = append(v, w)
		}
	}
	return v
}

func (f *fakeBoot) count(verb string) int {
	return strings.Count(strings.Join(f.verbs(), " ")+" ", verb+" ")
}

func helperRunning(in *simInput) *simInputProc {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.proc
}

// bootedWithHelper is a simulator the cache calls booted, with a live input
// helper started from a fake simcap.
func bootedWithHelper(t *testing.T) (*Simulator, *simInput, string) {
	t.Helper()
	bin, _, launches := fakeSimcapStale(t, 0)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"}, bin)
	in := s.input()
	t.Cleanup(in.close)
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	return s, in, launches
}

func TestBootAfterOutsideShutdownBoots(t *testing.T) {
	s, _, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutdown")

	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.verbs(), ","); got != "list,boot,bootstatus" {
		t.Errorf("calls = %q, want list,boot,bootstatus", got)
	}
	if s.BootsOnOpen() {
		t.Error("BootsOnOpen after a boot")
	}
}

func TestBootWhileBootedProbesOnceAndLeavesTheHelper(t *testing.T) {
	s, in, launches := bootedWithHelper(t)
	f := installFakeBoot(t, "Booted")
	f.listOut = func(state string) string { return "warning: noise\n" + listJSON(state) + "\ntrailing noise\n" }
	proc := helperRunning(in)
	before := launchCount(t, launches)

	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.all(); len(got) != 1 || got[0] != "list -j devices U1" {
		t.Errorf("calls = %q, want exactly one list -j devices U1", got)
	}
	if helperRunning(in) != proc || proc == nil {
		t.Error("a boot of a booted simulator replaced the input helper")
	}
	if n := launchCount(t, launches); n != before {
		t.Errorf("launches = %d, want %d", n, before)
	}
}

func TestRefreshStateThenBootSharesOneProbe(t *testing.T) {
	s, _, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Booted")
	old := simProbeReuse
	simProbeReuse = time.Minute
	t.Cleanup(func() { simProbeReuse = old })

	s.RefreshState(t.Context())
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("list"); n != 1 {
		t.Fatalf("lists after RefreshState + Boot = %d, want 1", n)
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("list"); n != 2 {
		t.Fatalf("lists after a second Boot = %d, want 2", n)
	}
	s.RefreshState(t.Context())
	s.RefreshState(t.Context())
	if n := f.count("list"); n != 4 {
		t.Fatalf("lists after two RefreshStates = %d, want 4", n)
	}
}

func TestRefreshStateDemotesButNeverPromotes(t *testing.T) {
	s, in, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutdown")

	s.RefreshState(t.Context())
	if !s.BootsOnOpen() {
		t.Error("a Shutdown probe left the simulator booted")
	}
	waitHelperGone(t, in)
	if n := f.count("boot"); n != 0 {
		t.Errorf("RefreshState ran simctl boot %d times", n)
	}

	f.states, f.nlist = []string{"Booted"}, 0
	s.RefreshState(t.Context())
	if !s.BootsOnOpen() {
		t.Error("a Booted probe promoted a simulator the cache calls down")
	}
}

func TestBootWaitsOutShuttingDown(t *testing.T) {
	s, _, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutting Down", "Shutting Down", "Shutdown")
	f.onBoot = func() {
		if n := f.nlistNow(); n != 3 {
			t.Errorf("boot ran after %d lists, want 3", n)
		}
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.verbs(), ","); got != "list,list,list,boot,bootstatus" {
		t.Errorf("calls = %q", got)
	}

	s2, _, _ := bootedWithHelper(t)
	f2 := installFakeBoot(t, "Shutting Down")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := s2.Boot(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want one wrapping DeadlineExceeded", err)
	}
	if n := f2.count("boot"); n != 0 {
		t.Errorf("boot ran %d times while the simulator was still shutting down", n)
	}
	if !s2.BootsOnOpen() {
		t.Error("BootsOnOpen is false after a probe saw Shutting Down")
	}
}

func (f *fakeBoot) nlistNow() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nlist
}

func TestBootFallsBackToTheCacheWhenTheProbeFails(t *testing.T) {
	cases := map[string]func(*fakeBoot){
		"hook error": func(f *fakeBoot) { f.listErr = errExit },
		"empty list": func(f *fakeBoot) { f.listOut = func(string) string { return `{"devices":{}}` } },
		"not json":   func(f *fakeBoot) { f.listOut = func(string) string { return "simctl: something broke" } },
	}
	for name, fail := range cases {
		t.Run(name+"/cached booted", func(t *testing.T) {
			s, in, launches := bootedWithHelper(t)
			f := installFakeBoot(t, "Booted")
			fail(f)
			var recs []map[string]any
			s.SetBootHooks(nil, func(r map[string]any) { recs = append(recs, r) })
			proc, before := helperRunning(in), launchCount(t, launches)

			if err := s.Boot(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := f.verbs(); len(got) != 1 || got[0] != "list" {
				t.Errorf("calls = %q, want one list", got)
			}
			if helperRunning(in) != proc || launchCount(t, launches) != before {
				t.Error("the input helper was touched")
			}
			if len(recs) != 1 || recs[0]["action"] != "probe" || recs[0]["error"] == nil {
				t.Errorf("trace = %v, want one probe record with an error", recs)
			}
		})
		t.Run(name+"/cached down", func(t *testing.T) {
			s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
			f := installFakeBoot(t, "Shutdown")
			fail(f)
			if err := s.Boot(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(f.verbs(), ","); got != "list,boot,bootstatus" {
				t.Errorf("calls = %q, want list,boot,bootstatus", got)
			}
		})
	}
}

func TestBootOfABootingSimulatorSkipsSimctlBoot(t *testing.T) {
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, "")
	f := installFakeBoot(t, "Booting")
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.verbs(), ","); got != "list,bootstatus" {
		t.Errorf("calls = %q, want list,bootstatus", got)
	}
}

func TestSimStateFrom(t *testing.T) {
	const rt = `"com.apple.CoreSimulator.SimRuntime.iOS-27-0"`
	dev := func(udid, state string) string { return `{"udid":"` + udid + `","state":"` + state + `"}` }
	tests := []struct {
		name, out, want string
		wantErr         bool
	}{
		{"booted", `{"devices":{` + rt + `:[` + dev("U1", "Booted") + `]}}`, "Booted", false},
		{"shutdown", `{"devices":{` + rt + `:[` + dev("U0", "Booted") + `,` + dev("U1", "Shutdown") + `]}}`, "Shutdown", false},
		{"shutting down", `{"devices":{` + rt + `:[` + dev("U1", "Shutting Down") + `]}}`, "Shutting Down", false},
		{"other udid only", `{"devices":{` + rt + `:[` + dev("U0", "Booted") + `]}}`, "", true},
		{"empty lists", `{"devices":{}}`, "", true},
		{"no state", `{"devices":{` + rt + `:[{"udid":"U1"}]}}`, "", true},
		{"noise without braces", "warning\n" + `{"devices":{` + rt + `:[` + dev("U1", "Booted") + `]}}` + "\ntrailing", "Booted", false},
		{"no json", "boom", "", true},
	}
	for _, tt := range tests {
		got, err := simStateFrom([]byte(tt.out), "U1")
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("%s: got %q, %v; want %q, err=%v", tt.name, got, err, tt.want, tt.wantErr)
		}
	}
}

func waitHelperGone(t *testing.T, in *simInput) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); helperRunning(in) != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the input helper survived the demotion")
		}
	}
}

// A listing that lands after RefreshState took its probe is newer than it, so
// the Boot that follows must not demote from the old answer.
func TestBootIgnoresAProbeASupersedingListingOvertook(t *testing.T) {
	s, in, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutdown", "Booted")
	old := simProbeReuse
	simProbeReuse = time.Minute
	t.Cleanup(func() { simProbeReuse = old })

	s.RefreshState(t.Context()) // Shutdown: demotes and keeps the answer for Boot
	waitHelperGone(t, in)
	s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"})
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	started := helperRunning(in)

	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.verbs(), ","); got != "list,list" {
		t.Errorf("calls = %q, want list,list (a second probe, no boot)", got)
	}
	if s.BootsOnOpen() {
		t.Error("the superseded Shutdown probe demoted the booted simulator")
	}
	if helperRunning(in) != started || started == nil {
		t.Error("the helper of the simulator the listing saw booted was closed")
	}
}

// A listing applied while the probe is still running supersedes its answer too.
func TestBootIgnoresAProbeALiveListingOvertakesInFlight(t *testing.T) {
	s, _, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutdown", "Booted")
	var once sync.Once
	f.hook = func(verb string) {
		if verb == "list" {
			once.Do(func() { s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"}) })
		}
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("boot"); n != 0 {
		t.Errorf("simctl boot ran %d times for a simulator the listing says is booted", n)
	}
	if s.BootsOnOpen() {
		t.Error("the stale Shutdown probe demoted a simulator a newer listing saw booted")
	}
}

// RefreshState must not return, leaving the flag stale, while another request
// is probing: that request's probe is about to correct the flag.
func TestRefreshStateWaitsForAProbeInFlight(t *testing.T) {
	s, _, _ := bootedWithHelper(t)
	f := installFakeBoot(t, "Shutdown")
	inList, releaseList, releaseBoot := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var nlist atomic.Int32
	f.hook = func(verb string) {
		switch verb {
		case "list":
			if nlist.Add(1) == 1 {
				close(inList)
				<-releaseList
			}
		case "bootstatus":
			<-releaseBoot
		}
	}
	booted := make(chan error, 1)
	go func() { booted <- s.Boot(context.Background()) }()
	<-inList

	refreshed := make(chan struct{})
	go func() { s.RefreshState(context.Background()); close(refreshed) }()
	select {
	case <-refreshed:
		t.Fatal("RefreshState returned while the flag was still stale")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseList)
	select {
	case <-refreshed:
	case <-time.After(5 * time.Second):
		t.Fatal("RefreshState never returned")
	}
	if !s.BootsOnOpen() {
		t.Error("the flag still says booted after RefreshState returned")
	}
	close(releaseBoot)
	if err := <-booted; err != nil {
		t.Fatal(err)
	}
}

// A swipe holding the input lock must not hold up a demotion.
func TestDemotionDoesNotWaitForAnInputCommandInFlight(t *testing.T) {
	s, in, _ := bootedWithHelper(t)
	installFakeBoot(t, "Shutdown")
	in.mu.Lock() // a command in flight
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			in.mu.Unlock()
		}
	}
	defer unlock()

	done := make(chan struct{})
	go func() { s.RefreshState(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RefreshState waited for the input command in flight")
	}
	if !s.BootsOnOpen() {
		t.Error("a Shutdown probe left the simulator booted")
	}
	unlock()
	waitHelperGone(t, in)
}

// The close a demotion queues must not stop a helper started after it.
func TestAsyncCloseSparesAHelperStartedAfterIt(t *testing.T) {
	_, in, _ := bootedWithHelper(t)
	in.mu.Lock()
	in.closeAsync() // queued behind the lock
	in.gone = in.proc.stop(simInputStopGrace)
	in.proc = nil
	if _, err := in.send(t.Context(), 0, "button home"); err != nil {
		in.mu.Unlock()
		t.Fatal(err)
	}
	fresh := in.proc
	in.mu.Unlock()

	time.Sleep(200 * time.Millisecond)
	if helperRunning(in) != fresh || fresh == nil {
		t.Error("the queued close stopped the helper started after the demotion")
	}
}

// A booted listing can start a fresh helper after a demotion decided and before
// its cleanup runs. The cleanup is for the helpers that existed at the decision.
func TestDemotionCleanupSparesAHelperStartedInTheGap(t *testing.T) {
	s, in, _ := bootedWithHelper(t)
	installFakeBoot(t, "Shutdown")
	in.close() // the old helper is already gone, as after an idle stop

	s.hingeSent.mu.Lock() // holds the demotion between releasing s.mu and its cleanup
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			s.hingeSent.mu.Unlock()
		}
	}
	defer unlock()
	done := make(chan struct{})
	go func() { s.RefreshState(context.Background()); close(done) }()
	for end := time.Now().Add(5 * time.Second); s.booted.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the probe never demoted the simulator")
		}
	}
	if _, err := in.do(t.Context(), 0, "button home"); err != nil {
		t.Fatal(err)
	}
	fresh := helperRunning(in)
	unlock()
	<-done

	time.Sleep(200 * time.Millisecond)
	if helperRunning(in) != fresh || fresh == nil {
		t.Error("the demotion's cleanup stopped a helper started after it decided")
	}
}

// A shutdown seen while a helper is still starting reaches that helper: the
// epoch it is tagged with is the one from before the process started.
func TestInvalidationDuringHelperStartupReachesTheNewHelper(t *testing.T) {
	dir := t.TempDir()
	gate, launches := filepath.Join(dir, "gate"), filepath.Join(dir, "launches")
	bin := filepath.Join(dir, "simcap")
	script := "#!/bin/sh\necho x >> \"" + launches + "\"\n" +
		"while read -r line; do\n" +
		"  if [ \"$line\" = route ]; then while [ ! -e \"" + gate + "\" ]; do sleep 0.01; done; echo 'ok legacy'; continue; fi\n" +
		"  echo ok\ndone\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	in := &simInput{bin: bin, udid: "U1"}
	t.Cleanup(in.close)

	did := make(chan error, 1)
	go func() { _, err := in.do(context.Background(), 0, "button home"); did <- err }()
	for end := time.Now().Add(5 * time.Second); launchCount(t, launches) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the helper never started")
		}
	}
	in.closeAsync() // the demotion lands while the helper is still routing
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-did; err != nil {
		t.Fatal(err)
	}
	waitHelperGone(t, in)
}

// A booted listing that lands during the probe means the cached flag read
// before it was stale: Boot must leave the healthy simulator and its helper alone.
func TestBootSparesAHelperWhenABootedListingLandsDuringTheProbe(t *testing.T) {
	bin, _, _ := fakeSimcapStale(t, 0)
	s := NewSimulator(SimInfo{UDID: "U1", Name: "iPhone", State: "Shutdown"}, bin)
	in := s.input()
	t.Cleanup(in.close)
	f := installFakeBoot(t, "Booted")
	var once sync.Once
	f.hook = func(verb string) {
		if verb != "list" {
			return
		}
		once.Do(func() {
			s.Update(SimInfo{UDID: "U1", Name: "iPhone", State: "Booted"})
			if _, err := in.do(context.Background(), 0, "button home"); err != nil {
				t.Error(err)
			}
		})
	}
	if err := s.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if helperRunning(in) == nil {
		t.Error("Boot closed the helper of a simulator a newer listing saw booted")
	}
	if got := strings.Join(f.verbs(), ","); got != "list,list" {
		t.Errorf("calls = %q, want list,list (a second probe, no boot)", got)
	}
}

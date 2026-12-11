package httpapi

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

func (r remoteRig) advance(d time.Duration) {
	r.endMu.Lock()
	defer r.endMu.Unlock()
	*r.clock = r.clock.Add(d)
}

// LOUPE_CLOUD_MAX_SESSIONS caps Firebase too, and a release Google has not
// confirmed still counts: the device may still bill.
func TestRemoteReserveRefusesPastTheSessionCap(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	cli := &fakeRemoteCLI{fail: map[string]string{"device remote remove": "Error: UNAVAILABLE: connection reset"}}
	rig := remoteServer(t, cli)
	key := rig.reserve(t)
	waitFor(t, func() bool { return rig.only(t).State == remoteActive })

	_, err := rig.rd.Reserve("demo-project", "tokay", 36, "Pixel 9")
	if !errors.Is(err, errBusy) {
		t.Fatalf("reserve past the cap = %v, want errBusy", err)
	}
	if rec := do(rig.s, http.MethodPost, "/api/remote", `{"project":"demo-project","codename":"tokay","api":36}`); rec.Code != http.StatusConflict {
		t.Fatalf("reserve past the cap = %d %s, want 409", rec.Code, rec.Body)
	}

	if rec := do(rig.s, http.MethodDelete, "/api/remote?key="+key, ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("release = %d %s, want 502", rec.Code, rec.Body)
	}
	if _, err := rig.rd.Reserve("demo-project", "tokay", 36, "Pixel 9"); !errors.Is(err, errBusy) {
		t.Fatalf("reserve while a release is unconfirmed = %v, want errBusy", err)
	}

	// The cap is read on each call.
	t.Setenv(cloud.EnvMaxSessions, "2")
	k2, err := rig.rd.Reserve("demo-project", "tokay", 36, "Pixel 9")
	if err != nil || k2 == "" {
		t.Fatalf("reserve under a raised cap = %q, %v", k2, err)
	}
	rig.rd.creating.Wait()
}

// A release Google refused is retried by the watcher with backoff until it
// goes through, without anyone pressing Release again.
func TestRemoteFailedReleaseIsRetriedWithBackoff(t *testing.T) {
	cli := &fakeRemoteCLI{fail: map[string]string{"device remote remove": "Error: UNAVAILABLE: connection reset"}}
	rig := remoteServer(t, cli)
	key := rig.reserve(t)
	waitFor(t, func() bool { return rig.only(t).State == remoteActive })
	if rec := do(rig.s, http.MethodDelete, "/api/remote?key="+key, ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("release = %d %s", rec.Code, rec.Body)
	}
	if n := cli.count(removeCall); n != 1 {
		t.Fatalf("removes = %d, want 1", n)
	}

	step := func() {
		rig.rd.RetryReleases()
		rig.rd.retrying.Wait()
	}
	step()
	if n := cli.count(removeCall); n != 2 {
		t.Fatalf("removes after the first retry = %d, want 2", n)
	}
	// Inside the backoff nothing runs.
	step()
	if n := cli.count(removeCall); n != 2 {
		t.Fatalf("removes inside the backoff = %d, want 2", n)
	}
	rig.advance(remoteReleaseRetryFirst)
	step()
	if n := cli.count(removeCall); n != 3 {
		t.Fatalf("removes after the backoff = %d, want 3", n)
	}
	// The wait doubles.
	rig.advance(remoteReleaseRetryFirst)
	step()
	if n := cli.count(removeCall); n != 3 {
		t.Fatalf("removes before the doubled wait = %d, want 3", n)
	}

	cli.setFail(nil)
	rig.advance(remoteReleaseRetryFirst)
	step()
	if got := rig.only(t); got.State != remoteEnded || got.ReleaseError != "" {
		t.Fatalf("after a retry that went through = %+v", got)
	}
	if got := onDisk(t, rig.rd.path, key); got.State != remoteEnded {
		t.Errorf("on disk = %+v", got)
	}
	rig.rd.mu.Lock()
	_, left := rig.rd.relWait[key]
	rig.rd.mu.Unlock()
	if left {
		t.Error("the backoff outlived the release")
	}
}

// No retry starts once exit has begun; exit's own release owns the row.
func TestRemoteReleaseRetryStopsWhenClosing(t *testing.T) {
	cli := &fakeRemoteCLI{fail: map[string]string{"device remote remove": "Error: UNAVAILABLE: connection reset"}}
	rig := remoteServer(t, cli)
	key := rig.reserve(t)
	waitFor(t, func() bool { return rig.only(t).State == remoteActive })
	if rec := do(rig.s, http.MethodDelete, "/api/remote?key="+key, ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("release = %d %s", rec.Code, rec.Body)
	}
	rig.rd.mu.Lock()
	rig.rd.closing = true
	rig.rd.mu.Unlock()
	rig.rd.RetryReleases()
	rig.rd.retrying.Wait()
	if n := cli.count(removeCall); n != 1 {
		t.Fatalf("removes while closing = %d, want 1", n)
	}
}

// Stopping by serial must reach the live reservation, not an ended row that
// kept the same serial: adb reuses localhost ports.
func TestCloudFirebaseStopByTargetPrefersLiveRow(t *testing.T) {
	rows := []RemoteReservation{
		{Key: "old", Target: "localhost:5555", State: remoteEnded},
		{Key: "live", Target: "localhost:5555", State: remoteActive},
		{Key: "gone", Target: "localhost:6666", State: remoteEnded},
		{Key: "unconfirmed", Target: "localhost:7777", State: remoteReleasing},
		{Key: "older", Target: "localhost:7777", State: remoteEnded},
	}
	for _, tc := range []struct{ in, want string }{
		{"localhost:5555", "live"},
		{"localhost:7777", "unconfirmed"},
		{"localhost:6666", "gone"},
		{"live", "live"},
		{"nothing", "nothing"},
	} {
		if got := firebaseStopKey(rows, tc.in); got != tc.want {
			t.Errorf("firebaseStopKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// End to end: an ended row listed first with the live row's serial.
	rig := remoteServer(t, &fakeRemoteCLI{})
	key := rig.reserve(t)
	waitFor(t, func() bool { return rig.only(t).State == remoteActive })
	target := rig.only(t).Target
	rig.rd.mu.Lock()
	rig.rd.items = append([]*RemoteReservation{{Key: "stale", Target: target, State: remoteEnded, EndedAt: *rig.clock}}, rig.rd.items...)
	rig.rd.mu.Unlock()
	if _, err := (firebaseCloudAdapter{rd: rig.rd}).Stop(t.Context(), target); err != nil {
		t.Fatalf("stop by target: %v", err)
	}
	for _, r := range rig.rd.List() {
		if r.Key == key && r.State != remoteEnded {
			t.Errorf("live row after stop by target = %+v", r)
		}
	}
	if n := rig.cli.count(removeCall); n != 1 {
		t.Errorf("removes = %d, want 1", n)
	}
}

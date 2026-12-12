package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

func (r *revylRig) stops() int { return len(r.argvMatching("device", "stop")) }

// failedStop starts a device and fails its first stop.
func (r *revylRig) failedStop() RevylDevice {
	r.t.Helper()
	dev := r.started()
	r.file("device-stop.fail", "Error: network unreachable\n")
	if rec := do(r.s, http.MethodDelete, "/api/revyl?target="+dev.Target, ""); rec.Code != http.StatusBadGateway {
		r.t.Fatalf("failed stop = %d %s", rec.Code, rec.Body)
	}
	return dev
}

// dueNow makes every waiting retry due.
func (r *revylRig) dueNow() {
	r.rv.mu.Lock()
	defer r.rv.mu.Unlock()
	for _, it := range r.rv.items {
		it.retryAt = time.Time{}
	}
}

// LOUPE_CLOUD_MAX_SESSIONS caps Revyl too. A device loupe started counts
// until its stop goes through; one adopted from the account does not.
func TestRevylStartRefusesPastTheSessionCap(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	rig := revylServer(t)
	rig.failedStop()

	if _, err := rig.rv.Start(StartRevylRequest{Platform: "android"}); !errors.Is(err, errRevylBusy) {
		t.Fatalf("start past the cap with a stop pending = %v, want errRevylBusy", err)
	}
	if rec := do(rig.s, http.MethodPost, "/api/revyl", `{"platform":"android"}`); rec.Code != http.StatusConflict {
		t.Fatalf("start past the cap = %d %s, want 409", rec.Code, rec.Body)
	}
	if _, err := (revylCloudAdapter{rv: rig.rv}).Start(t.Context(), cloud.StartRequest{Platform: "android"}); cloud.HTTPStatus(err) != http.StatusConflict {
		t.Fatalf("cloud start past the cap = %v (%d), want 409", err, cloud.HTTPStatus(err))
	}

	rig.rv.mu.Lock()
	rig.rv.items[0].Adopted = true
	rig.rv.mu.Unlock()
	rig.file("device-start.fail", "Error: no devices\n")
	if _, err := rig.rv.Start(StartRevylRequest{Platform: "android"}); err != nil {
		t.Fatalf("start with only an adopted device held = %v", err)
	}
	rig.waitFor("the start to end", func() bool {
		rig.rv.mu.Lock()
		defer rig.rv.mu.Unlock()
		return !rig.rv.starting
	})
}

// A failed stop is retried with backoff until Revyl confirms it, and the
// device stays stopping the whole time.
func TestRevylFailedStopIsRetriedWithBackoff(t *testing.T) {
	rig := revylServer(t)
	dev := rig.failedStop()
	if n := rig.stops(); n != 1 {
		t.Fatalf("stops = %d, want 1", n)
	}

	rig.rv.RetryStops(t.Context())
	if n := rig.stops(); n != 1 {
		t.Fatalf("stops inside the backoff = %d, want 1", n)
	}
	rig.dueNow()
	rig.rv.RetryStops(t.Context())
	if n := rig.stops(); n != 2 {
		t.Fatalf("stops once due = %d, want 2", n)
	}
	rig.rv.mu.Lock()
	wait := rig.rv.items[0].retryWait
	rig.rv.mu.Unlock()
	if wait != 2*revylStopRetryFirst {
		t.Errorf("wait after two failures = %v, want %v", wait, 2*revylStopRetryFirst)
	}
	if l := rig.list(); len(l) != 1 || l[0].State != revylStopping || l[0].StopError == "" {
		t.Fatalf("after a failed retry = %+v", l)
	}

	rig.remove("device-stop.fail")
	rig.file("device-stop.json", `{"stopped":true}`)
	rig.dueNow()
	rig.rv.RetryStops(t.Context())
	if l := rig.list(); len(l) != 0 {
		t.Fatalf("after a retry that went through = %+v", l)
	}
	if _, ok := targetRow(t, rig.s, dev.Target); ok {
		t.Error("the target outlived the stop")
	}
}

// Sync never puts a device whose stop failed back to active. If Revyl no
// longer lists its session, it has ended and the row goes.
func TestRevylSyncKeepsAFailedStopStoppingUntilTheSessionEnds(t *testing.T) {
	rig := revylServer(t)
	dev := rig.failedStop()
	rig.rv.listGrace = 0

	rig.file("device-list.json", `[`+revylStartJSON+`]`)
	rig.rv.Sync(t.Context())
	if l := rig.list(); len(l) != 1 || l[0].State != revylStopping {
		t.Fatalf("after a sync that lists it = %+v", l)
	}

	rig.file("device-list.json", `[]`)
	rig.rv.Sync(t.Context())
	if l := rig.list(); len(l) != 0 {
		t.Fatalf("after a sync that no longer lists it = %+v", l)
	}
	if _, ok := targetRow(t, rig.s, dev.Target); ok {
		t.Error("the target outlived the session")
	}
}

// Exit tries a failed stop once more instead of leaving the device billing.
func TestRevylStopAllRetriesAFailedStop(t *testing.T) {
	rig := revylServer(t)
	rig.failedStop()
	rig.remove("device-stop.fail")
	rig.file("device-stop.json", `{"stopped":true}`)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rig.rv.StopAll(ctx)
	if n := rig.stops(); n != 2 {
		t.Errorf("stops = %d, want 2", n)
	}
	if l := rig.list(); len(l) != 0 {
		t.Errorf("after exit = %+v", l)
	}
	// Nothing retries once exit has begun.
	rig.rv.RetryStops(t.Context())
	if n := rig.stops(); n != 2 {
		t.Errorf("stops after exit = %d, want 2", n)
	}
}

// A start that fails after Revyl brought a device up leaves a session that
// bills. Its stop goes through the same lifecycle as any other: while it
// fails the row stays stopping, counts toward the cap and is retried, and
// once Revyl confirms it the row shows the start's failure.
func TestRevylFailedStartsLeftoverIsRetriedUntilItStops(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	rig := revylServer(t)
	rig.file("device-start.out", revylStartJSON)
	rig.file("device-start.fail", "Error: device did not connect\n")
	rig.file("device-stop.fail", "Error: network unreachable\n")

	key, err := rig.rv.Start(StartRevylRequest{Platform: "android"})
	if err != nil {
		t.Fatal(err)
	}
	rig.waitFor("the start and its cleanup stop", func() bool {
		rig.rv.mu.Lock()
		defer rig.rv.mu.Unlock()
		it := rig.rv.findLocked(key)
		return !rig.rv.starting && rig.stops() == 1 && it != nil && it.stopDone == nil
	})
	retained := func(stops int) {
		t.Helper()
		if n := rig.stops(); n != stops {
			t.Fatalf("stops = %d, want %d", n, stops)
		}
		l := rig.list()
		if len(l) != 1 || l[0].State != revylStopping || l[0].StopError == "" || l[0].SessionID != "6f1c2a8e-3b4d-4e5f-9a0b-1c2d3e4f5a6b" {
			t.Fatalf("list = %+v, want the leftover session stopping with its stop error", l)
		}
		if _, err := rig.rv.Start(StartRevylRequest{Platform: "android"}); !errors.Is(err, errRevylBusy) {
			t.Fatalf("start with the leftover unstopped = %v, want errRevylBusy", err)
		}
	}
	retained(1)

	rig.dueNow()
	rig.rv.RetryStops(t.Context())
	retained(2)

	rig.remove("device-stop.fail")
	rig.file("device-stop.json", `{"stopped":true}`)
	rig.dueNow()
	rig.rv.RetryStops(t.Context())
	if n := rig.stops(); n != 3 {
		t.Fatalf("stops = %d, want 3", n)
	}
	l := rig.list()
	if len(l) != 1 || l[0].State != revylFailed || !strings.Contains(l[0].Error, "device did not connect") || l[0].SessionID != "" {
		t.Fatalf("list = %+v, want the start's failure once the stop went through", l)
	}
	if rig.rv.holding(true) {
		t.Error("the stopped leftover still holds a slot")
	}
}

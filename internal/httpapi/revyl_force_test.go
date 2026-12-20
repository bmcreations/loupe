package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// cloudDelete is DELETE /api/cloud/revyl/sessions with a query string.
func (r *revylRig) cloudDelete(query string) *httptest.ResponseRecorder {
	r.t.Helper()
	if r.s.cloud == nil {
		r.s.SetCloudRegistry(cloud.NewRegistry())
	}
	rec := httptest.NewRecorder()
	r.s.Handler().ServeHTTP(rec, cloudJSONRequest(http.MethodDelete, "/api/cloud/revyl/sessions?"+query, ""))
	return rec
}

// A row stuck stopping holds a slot of LOUPE_CLOUD_MAX_SESSIONS. A plain
// DELETE only retries the stop, so while Revyl keeps failing it the slot
// stays taken; force=1 and force=true drop the row and free it, and any
// other value of force is a plain DELETE.
func TestRevylForceDropsAStuckStopAndFreesItsSlot(t *testing.T) {
	t.Setenv(cloud.EnvMaxSessions, "1")
	startRefused := func(rig *revylRig) bool {
		t.Helper()
		_, err := rig.rv.Start(StartRevylRequest{Platform: "android"})
		if err == nil {
			// The start went through; let it finish so the test ends clean.
			rig.waitFor("the start to end", func() bool {
				rig.rv.mu.Lock()
				defer rig.rv.mu.Unlock()
				return !rig.rv.starting
			})
			return false
		}
		return true
	}

	for _, force := range []string{"force=1", "force=true"} {
		t.Run(force, func(t *testing.T) {
			rig := revylServer(t)
			dev := rig.failedStop()
			if !startRefused(rig) {
				t.Fatal("a row stuck stopping did not count toward the cap")
			}

			// The stop still fails, so the force attempt fails too and the
			// row is dropped with a warning.
			rec := rig.cloudDelete("key=" + dev.Key + "&" + force)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", force, rec.Code, rec.Body)
			}
			var resp CloudSessionsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(resp.Warning, "may still be running and billed") {
				t.Errorf("warning = %q", resp.Warning)
			}
			if len(resp.Sessions) != 0 {
				t.Errorf("sessions after the drop = %+v", resp.Sessions)
			}
			if n := rig.stops(); n != 2 {
				t.Errorf("stops = %d, want the failed one plus the force attempt", n)
			}
			if l := rig.list(); len(l) != 0 {
				t.Fatalf("list after the drop = %+v", l)
			}
			if _, ok := targetRow(t, rig.s, dev.Target); ok {
				t.Error("the target outlived the drop")
			}
			if startRefused(rig) {
				t.Error("the slot is still taken after the drop")
			}
		})
	}

	// force=0 and anything else but 1 or true is an ordinary stop: it
	// retries, fails again, and the row stays stopping and counted.
	for _, force := range []string{"force=0", "force=false", "force=yes", "force=", "force=TRUE"} {
		t.Run("not "+force, func(t *testing.T) {
			rig := revylServer(t)
			dev := rig.failedStop()
			rec := rig.cloudDelete("key=" + dev.Key + "&" + force)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("%s = %d %s, want 502 from the failed stop", force, rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), "warning") {
				t.Errorf("a plain DELETE answered with a warning: %s", rec.Body)
			}
			if l := rig.list(); len(l) != 1 || l[0].State != revylStopping || l[0].StopError == "" {
				t.Fatalf("list = %+v, want the row still stopping", l)
			}
			if !startRefused(rig) {
				t.Error("the stuck row stopped counting without a force")
			}
		})
	}

	t.Run("no force counts until a stop goes through", func(t *testing.T) {
		rig := revylServer(t)
		dev := rig.failedStop()
		rig.remove("device-stop.fail")
		rig.file("device-stop.json", `{"stopped":true}`)
		if rec := rig.cloudDelete("key=" + dev.Key); rec.Code != http.StatusOK {
			t.Fatalf("delete after Revyl recovered = %d %s", rec.Code, rec.Body)
		}
		if startRefused(rig) {
			t.Error("the slot is still taken after a stop that went through")
		}
	})
}

// A force whose extra stop goes through drops the row quietly.
func TestRevylForceWhenTheStopNowSucceedsHasNoWarning(t *testing.T) {
	rig := revylServer(t)
	dev := rig.failedStop()
	rig.remove("device-stop.fail")
	rig.file("device-stop.json", `{"stopped":true}`)

	rec := rig.cloudDelete("target=" + dev.Target + "&force=1")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "warning") {
		t.Fatalf("force = %d %s", rec.Code, rec.Body)
	}
	if l := rig.list(); len(l) != 0 {
		t.Fatalf("list = %+v", l)
	}
}

// Force is for a stuck stop only: an active device, an unknown key and a
// stop already in flight are not dropped.
func TestRevylForceRefusesWhatIsNotStuck(t *testing.T) {
	rig := revylServer(t)
	dev := rig.started()

	if rec := rig.cloudDelete("key=" + dev.Key + "&force=1"); rec.Code != http.StatusConflict {
		t.Fatalf("force on an active device = %d %s, want 409", rec.Code, rec.Body)
	}
	if l := rig.list(); len(l) != 1 || l[0].State != revylActive {
		t.Fatalf("list = %+v, want the device still active", l)
	}
	if n := rig.stops(); n != 0 {
		t.Errorf("a refused force ran %d stops", n)
	}
	if rec := rig.cloudDelete("key=nope&force=1"); rec.Code != http.StatusNotFound {
		t.Fatalf("force on an unknown key = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := rig.cloudDelete("force=1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("force without a key = %d %s, want 400", rec.Code, rec.Body)
	}

	// A stop in flight.
	rig.rv.mu.Lock()
	rig.rv.items[0].State = revylStopping
	rig.rv.items[0].stopDone = make(chan struct{})
	rig.rv.mu.Unlock()
	if rec := rig.cloudDelete("key=" + dev.Key + "&force=1"); rec.Code != http.StatusConflict {
		t.Fatalf("force during a stop = %d %s, want 409", rec.Code, rec.Body)
	}
}

// A force's stop outlives the request. A client that gives up or
// disconnects mid-force cancels the request's context; the stop must still
// run to Revyl's answer, or a stop that would have gone through is killed
// and the row dropped with a billing warning.
func TestRevylForceStopOutlivesACancelledRequest(t *testing.T) {
	rig := revylServer(t)
	dev := rig.failedStop()
	rig.remove("device-stop.fail")
	rig.file("device-stop.json", `{"stopped":true}`)
	rig.file("device-stop.hold", "")
	rig.remove("finished.log")
	if rig.s.cloud == nil {
		rig.s.SetCloudRegistry(cloud.NewRegistry())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := cloudJSONRequest(http.MethodDelete, "/api/cloud/revyl/sessions?key="+dev.Key+"&force=1", "").WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		rig.s.Handler().ServeHTTP(rec, req)
	}()

	rig.waitFor("the force's stop to start", func() bool { return rig.stops() == 2 })
	cancel()
	// Long enough for a stop bound to the request to be killed.
	time.Sleep(200 * time.Millisecond)
	rig.remove("device-stop.hold")
	<-done

	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "warning") {
		t.Fatalf("force = %d %s, want 200 without a warning", rec.Code, rec.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(rig.dir, "finished.log")); !strings.Contains(string(b), "device stop") {
		t.Errorf("the force's stop did not run to completion: finished.log = %q", b)
	}
	if l := rig.list(); len(l) != 0 {
		t.Fatalf("list = %+v, want the row dropped", l)
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	for _, rec := range rig.trace {
		if rec["action"] == "abandon" {
			t.Errorf("the row was abandoned rather than stopped: %v", rec)
		}
	}
}

// A force drops the row before it unregisters the target, and the session
// keeps the same target ID if Revyl still lists it. A sync in that window
// must not adopt the session, or the force's cleanup unregisters the target
// the sync just registered and the adopted row is left without one.
func TestRevylForceCleanupDoesNotRemoveAReadoptedTarget(t *testing.T) {
	rig := revylServer(t)
	dev := rig.failedStop()
	rig.file("device-list.json", `[`+revylStartJSON+`]`)

	real := rig.rv.unregister
	rig.rv.unregister = func(id, reason string) {
		if reason == "abandoned" {
			// The window between the row going and the target going.
			rig.rv.Sync(t.Context())
		}
		real(id, reason)
	}
	// Syncs from elsewhere, as Watch and the API run them, for -race.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				rig.rv.Sync(t.Context())
			}
		}
	}()

	rec := rig.cloudDelete("key=" + dev.Key + "&force=1")
	close(stop)
	wg.Wait()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "may still be running and billed") {
		t.Fatalf("force = %d %s", rec.Code, rec.Body)
	}

	// Revyl still lists it, so the next sync adopts it, with its target.
	rig.rv.Sync(t.Context())
	l := rig.list()
	if len(l) != 1 || !l[0].Adopted || l[0].State != revylActive {
		t.Fatalf("list = %+v, want the session adopted once", l)
	}
	if _, ok := targetRow(t, rig.s, l[0].Target); !ok {
		t.Fatalf("the adopted row %s has no target", l[0].Target)
	}
}

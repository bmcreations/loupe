package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

func followServer() *Server {
	return NewServer(NewManager(target.Options{}), fstest.MapFS{}, nil)
}

func getFollow(t *testing.T, s *Server, query string) FollowResponse {
	t.Helper()
	w := doRecord(s, http.MethodGet, "/api/follow?"+query, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("follow %s: %d %s", query, w.Code, w.Body)
	}
	return decode[FollowResponse](t, w)
}

func TestFollowSelection(t *testing.T) {
	if !slices.Contains(Capabilities, CapFollow) {
		t.Fatal("missing follow capability")
	}
	for _, c := range loadFollowCases(t).Select {
		t.Run(c.Name, func(t *testing.T) {
			s := followServer()
			now := time.Now()
			for _, row := range c.Targets {
				s.mgr.Register(&lifeTarget{describingTarget: describingTarget{id: row.ID}, boots: row.State != "up"})
				if !row.Available {
					s.mgr.presence[row.ID] = "offline"
				}
				s.claims.handsOff[row.ID] = row.HandsOff
				if cl := row.Claim; cl != nil {
					s.claims.claims[row.ID] = &claim{agent: cl.Agent, session: cl.Session, since: cl.Since, seen: now}
				}
				if row.DrivenBy != "" {
					s.claims.driving[row.ID] = driver{agent: row.DrivenBy, since: *row.DrivenSince, at: now}
				}
			}
			for _, b := range c.Boots {
				defer s.mgr.follow.boot(b.Target, inputCaller{agent: b.Agent, session: b.Session}, b.Since)()
			}
			got := getFollow(t, s, "mode="+url.QueryEscape(c.Mode))
			want := c.Want
			want.Mode, want.Rev = c.Mode, got.Rev
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestFollowBadQuery(t *testing.T) {
	s := followServer()
	queries := []string{"", "mode=active&after=-1", "mode=active&after=x", "mode=active&waitMs=-1", "mode=active&waitMs=1s"}
	for _, mode := range loadFollowCases(t).BadModes {
		queries = append(queries, "mode="+url.QueryEscape(mode))
	}
	for _, q := range queries {
		if w := doRecord(s, http.MethodGet, "/api/follow?"+q, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", q, w.Code)
		}
	}
}

func TestFollowLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := followServer()
		now := time.Now()
		initial := getFollow(t, s, "mode=active")
		if initial.Rev <= 0 || !time.Now().Equal(now) {
			t.Fatalf("initial poll: %+v after %s", initial, time.Since(now))
		}
		q := fmt.Sprintf("mode=active&after=%d", initial.Rev)
		for suffix, wait := range map[string]time.Duration{
			"":                         25 * time.Second,
			"&waitMs=0":                0,
			"&waitMs=19":               19 * time.Millisecond,
			"&waitMs=9999999999999999": 30 * time.Second,
		} {
			start := time.Now()
			got := getFollow(t, s, q+suffix)
			if !reflect.DeepEqual(got, initial) || time.Since(start) != wait {
				t.Errorf("%q: %+v after %s, want same response after %s", suffix, got, time.Since(start), wait)
			}
		}
		start := time.Now()
		if got := getFollow(t, s, "mode=active&after=999"); got.Rev != initial.Rev || time.Now() != start {
			t.Fatal("a future revision must also return at once")
		}
	})
}

func pollFollow(ctx context.Context, s *Server, rev int64) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/follow?mode=active&after=%d", rev), nil)
		s.handleFollow(w, r)
		done <- w
	}()
	return done
}

func TestFollowBroadcastAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := followServer()
		first := getFollow(t, s, "mode=active")
		ctx, cancel := context.WithCancel(t.Context())
		a := pollFollow(ctx, s, first.Rev)
		b := pollFollow(t.Context(), s, first.Rev)
		c := pollFollow(t.Context(), s, first.Rev)
		synctest.Wait()
		start := time.Now()
		cancel()
		if w := <-a; w.Body.Len() != 0 {
			t.Fatalf("cancelled poll wrote %s", w.Body)
		}
		s.mgr.Register(&describingTarget{id: "d"})
		for _, ch := range []<-chan *httptest.ResponseRecorder{b, c} {
			if got := decode[FollowResponse](t, <-ch); got.Rev <= first.Rev || time.Since(start) != 0 {
				t.Fatalf("poll got %+v after %s", got, time.Since(start))
			}
		}
	})
}

func TestFollowChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := followServer()
		d := &lifeTarget{describingTarget: describingTarget{id: "avd:test"}, boots: true}
		s.mgr.Register(d)
		get := func() FollowResponse { return getFollow(t, s, "mode=active") }
		prev := get()
		check := func(reason, readiness string) {
			t.Helper()
			got := get()
			if got.Rev <= prev.Rev || got.Reason != reason || got.Readiness != readiness {
				t.Fatalf("after %+v got %+v, want %s/%s", prev, got, reason, readiness)
			}
			prev = got
		}
		s.claims.acted(d.id, "a")
		check(FollowDriven, FollowWaiting)
		time.Sleep(time.Second)
		s.claims.acted(d.id, "a")
		if got := get(); !reflect.DeepEqual(got, prev) {
			t.Fatalf("repeat input restarted the run: %+v", got)
		}
		s.claims.acted(d.id, "b")
		check(FollowDriven, FollowWaiting)
		if got := getFollow(t, s, fmt.Sprintf("mode=active&after=%d", prev.Rev)); got.Reason != FollowNone || got.Rev <= prev.Rev {
			t.Fatalf("input did not expire: %+v", got)
		}
		s.claims.take(d.id, "a", "s", "")
		check(FollowClaim, FollowWaiting)
		s.claims.take(d.id, "a", "s", "")
		if got := get(); got.Rev != prev.Rev {
			t.Fatalf("renewal changed revision: %+v", got)
		}
		s.claims.setHandsOff(d.id, true)
		check(FollowClaim, FollowBlocked)
		s.claims.setHandsOff(d.id, false)
		check(FollowClaim, FollowWaiting)
		s.claims.release(d.id, "a", "s", false)
		check(FollowNone, FollowNone)
		s.claims.take(d.id, "a", "s", "")
		check(FollowClaim, FollowWaiting)
		time.Sleep(claimLease)
		check(FollowNone, FollowNone)
		s.claims.take(d.id, "a", "s", "")
		check(FollowClaim, FollowWaiting)
		s.mgr.Unregister(d.id)
		check(FollowNone, FollowNone)
		if d.calls.Load() != 0 || d.refreshes.Load() != 0 || d.bootCalls.Load() != 0 {
			t.Fatal("follow probed or booted a target")
		}
	})
}

func TestFollowBoot(t *testing.T) {
	for _, wait := range []string{"0", "1m"} {
		t.Run(wait, func(t *testing.T) {
			s := followServer()
			d := &lifeTarget{describingTarget: describingTarget{id: "avd:test"}, boots: true, bootEntered: make(chan struct{}, 1), holdBoot: make(chan struct{})}
			s.mgr.Register(d)
			before := getFollow(t, s, "mode=active")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- doRecord(s, http.MethodPost, "/api/devices/boot?target=avd:test&wait="+wait, as("a", "s"))
			}()
			select {
			case <-d.bootEntered:
			case <-time.After(3 * time.Second):
				close(d.holdBoot)
				t.Fatal("boot did not start")
			}
			if wait == "0" {
				if w := answer(t, done); w.Code != http.StatusAccepted {
					t.Fatalf("background boot: %d %s", w.Code, w.Body)
				}
			}
			during := getFollow(t, s, "mode=session:s")
			close(d.holdBoot)
			if during.Rev <= before.Rev || during.Reason != FollowBoot || during.State != "booting" || during.Agent != "a" || during.Session != "s" {
				t.Fatalf("boot: %+v", during)
			}
			if wait != "0" {
				if w := answer(t, done); w.Code != http.StatusOK {
					t.Fatalf("boot: %d %s", w.Code, w.Body)
				}
			}
			after := decode[FollowResponse](t, answer(t, pollFollow(t.Context(), s, during.Rev)))
			if after.Rev <= during.Rev || after.Target != nil {
				t.Fatalf("after boot: %+v", after)
			}
		})
	}
}

func TestFollowJoinedBackgroundBoot(t *testing.T) {
	s := followServer()
	d := &lifeTarget{describingTarget: describingTarget{id: "avd:test"}, boots: true, holdBoot: make(chan struct{}), bootEntered: make(chan struct{}, 3)}
	s.mgr.Register(d)
	const path = "/api/devices/boot?target=avd:test&wait=0"
	for _, session := range []string{"first", "second", "second"} {
		if w := doRecord(s, http.MethodPost, path, as("agent", session)); w.Code != http.StatusAccepted {
			close(d.holdBoot)
			t.Fatalf("boot: %d %s", w.Code, w.Body)
		}
	}
	for _, session := range []string{"first", "second"} {
		got := getFollow(t, s, "mode=session:"+session)
		if got.Reason != FollowBoot || got.Session != session || got.Readiness != FollowWaiting {
			t.Errorf("session %s: %+v", session, got)
		}
	}
	rev, _, boots := s.mgr.follow.watch()
	close(d.holdBoot)
	after := decode[FollowResponse](t, answer(t, pollFollow(t.Context(), s, rev)))
	if len(boots) != 2 || after.Target != nil || d.bootCalls.Load() != 1 {
		t.Fatalf("%d session entries, after %+v, %d boots", len(boots), after, d.bootCalls.Load())
	}
}

func TestFollowIdleSimulatorShutdown(t *testing.T) {
	s := followServer()
	sim := bootedSim(t, s.mgr, "SIM-FOLLOW")
	s.claims.acted(sim.ID(), "a")
	before := getFollow(t, s, "mode=active")
	old := stopSim
	t.Cleanup(func() { stopSim = old })
	stopSim = func(sim *ios.Simulator, _ context.Context, _ time.Duration, _ func() bool) (bool, error) {
		info := sim.Info()
		info.State = "Shutdown"
		sim.Update(info)
		return true, nil
	}
	s.mgr.stopIdleSimulator(t.Context(), sim, time.Minute)
	after := getFollow(t, s, "mode=active")
	if before.Readiness != FollowReady || after.Readiness != FollowWaiting || after.Rev <= before.Rev {
		t.Fatalf("idle shutdown: before %+v, after %+v", before, after)
	}
}

func TestFollowSharedClaims(t *testing.T) {
	fastWaitTick(t)
	path := filepath.Join(t.TempDir(), "claims.json")
	s := followServer()
	s.mgr.Register(&describingTarget{id: "d"})
	other := newClaimBook(nil)
	for _, book := range []*claimBook{s.claims, other} {
		if err := book.loadClaims("", path); err != nil {
			t.Fatal(err)
		}
	}
	before := getFollow(t, s, "mode=active")
	poll := pollFollow(t.Context(), s, before.Rev)
	notAnswered(t, poll)
	if got, _, err := other.take("d", "a", "s", ""); err != nil || got == nil {
		t.Fatalf("take: %v %v", got, err)
	}
	got := decode[FollowResponse](t, answer(t, poll))
	if got.Rev <= before.Rev || got.Session != "s" {
		t.Fatalf("shared claim: %+v", got)
	}
}

func TestFollowPhoneNeedsCable(t *testing.T) {
	s := followServer()
	phone := iphoneWiFi
	phone.OSVersion = "26.6"
	id := ios.DeviceID(phone)
	s.mgr.SyncIOSDevices([]ios.DeviceInfo{phone})
	s.claims.take(id, "a", "s", "")
	before := getFollow(t, s, "mode=active")
	row := infoFor(t, s.mgr, id)
	if before.Readiness != FollowBlocked || row.Available || row.Reason != ios.ErrIOSStreamNeedsCable.Error() || row.Transport != "wifi" {
		t.Fatalf("follow %+v, row %+v", before, row)
	}
	phone.Transport = "wired"
	s.mgr.SyncIOSDevices([]ios.DeviceInfo{phone})
	after := getFollow(t, s, "mode=active")
	if after.Rev <= before.Rev || after.Readiness != FollowReady {
		t.Fatalf("after connecting the cable: %+v", after)
	}
}

func TestFollowPeers(t *testing.T) {
	s := followServer()
	row := TargetInfo{ID: "other/d", Server: "other", Available: true, DrivenBy: "a"}
	s.mgr.SetPeerRows([]TargetInfo{row})
	before := getFollow(t, s, "mode=active")
	s.mgr.SetPeerRows([]TargetInfo{row})
	if next := getFollow(t, s, "mode=active"); before.Reason != FollowDriven || !reflect.DeepEqual(before, next) {
		t.Fatalf("unchanged peer: %+v then %+v", before, next)
	}
	row.Claim = &ClaimInfo{Agent: "b", Session: "s", Since: time.Now()}
	s.mgr.UpdatePeerRow(row)
	got := getFollow(t, s, "mode=session:s")
	if got.Rev <= before.Rev || got.Reason != FollowClaim || *got.Target != row.ID {
		t.Fatalf("peer claim: %+v", got)
	}
	s.mgr.SetPeerRows(nil)
	if after := getFollow(t, s, "mode=active"); after.Rev <= got.Rev || after.Target != nil {
		t.Fatalf("gone peer: %+v", after)
	}
}

// Race publication against entering the wait. If the revision and channel
// come from different snapshots, a reader can sleep past the only change.
func TestFollowClaimRace(t *testing.T) {
	s := followServer()
	s.mgr.Register(&describingTarget{id: "d"})
	current := getFollow(t, s, "mode=active")
	for i := range 20 {
		wait := pollFollow(t.Context(), s, current.Rev)
		if i%2 == 0 {
			s.claims.take("d", "a", "s", "")
		} else {
			s.claims.release("d", "a", "s", false)
		}
		next := decode[FollowResponse](t, answer(t, wait))
		if next.Rev <= current.Rev || (next.Target != nil) != (i%2 == 0) {
			t.Fatalf("step %d: %+v then %+v", i, current, next)
		}
		current = next
	}
}

func TestFollowCancellationDuringClaimWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := followServer()
		rev := getFollow(t, s, "mode=active").Rev
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.claims.mu.Lock()
		defer s.claims.mu.Unlock()
		done := pollFollow(ctx, s, rev)
		synctest.Wait()
		cancel()
		if w := answer(t, done); w.Body.Len() != 0 {
			t.Fatalf("cancelled poll wrote %s", w.Body)
		}
	})
}

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// countedTarget counts every action that reaches the device.
type countedTarget struct {
	fakeAgentTarget
	actions atomic.Int32
}

func (c *countedTarget) Tap(context.Context, int, int) error { c.actions.Add(1); return nil }
func (c *countedTarget) Swipe(context.Context, int, int, int, int, int) error {
	c.actions.Add(1)
	return nil
}
func (c *countedTarget) TypeText(context.Context, string) error { c.actions.Add(1); return nil }
func (c *countedTarget) PressKey(context.Context, int) error    { c.actions.Add(1); return nil }

func arbServer(t *testing.T) (*Server, *countedTarget, *time.Time) {
	t.Helper()
	d := &countedTarget{fakeAgentTarget: fakeAgentTarget{id: "dev1", screenW: 1080, screenH: 2400}}
	m := NewManager(target.Options{})
	m.Register(d)
	s := &Server{mgr: m, token: "secret", claims: newClaimBook(nil), flags: newFlagStore()}
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	s.claims.now = func() time.Time { return now }
	t.Cleanup(func() {
		if n := d.actions.Load(); n != 0 {
			t.Errorf("%d actions reached the device, want none", n)
		}
	})
	return s, d, &now
}

func arbReq(s *Server, hdr map[string]string) *httptest.ResponseRecorder {
	return serveOn(s, http.MethodPost, "/api/arbitrate?target=dev1", "", hdr)
}

func wantAllowed(t *testing.T, w *httptest.ResponseRecorder, id string) {
	t.Helper()
	var got ArbitrationResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != (ArbitrationResponse{Target: id, Allowed: true}) {
		t.Fatalf("arbitrate = %d %s, want 200 allowed on %s", w.Code, w.Body, id)
	}
}

func wantRefused(t *testing.T, w *httptest.ResponseRecorder, code string) ErrorResponse {
	t.Helper()
	e := decodeErr(t, w)
	if w.Code != http.StatusConflict || e.Code != code {
		t.Fatalf("arbitrate = %d %s, want 409 %s", w.Code, w.Body, code)
	}
	return e
}

var (
	arbS1 = map[string]string{HeaderAgent: "claude", HeaderSession: "s1"}
	arbS2 = map[string]string{HeaderAgent: "claude", HeaderSession: "s2"}
)

func TestArbitrateAllowsAFreeTargetAndItsHolder(t *testing.T) {
	s, _, _ := arbServer(t)
	wantAllowed(t, arbReq(s, arbS1), "dev1")
	if n := len(s.claims.list()); n != 0 {
		t.Fatalf("arbitrate made %d claims", n)
	}
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	wantAllowed(t, arbReq(s, arbS1), "dev1")
}

// A claim binds the answer to the session, not to the agent's name.
func TestArbitrateRefusesAnotherSessionsClaim(t *testing.T) {
	s, _, _ := arbServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	for _, hdr := range []map[string]string{arbS2, {HeaderAgent: "claude"}, {HeaderAgent: "codex", HeaderSession: "s2"}} {
		e := wantRefused(t, arbReq(s, hdr), ErrCodeClaimed)
		if e.Claim == nil || e.Claim.Session != "s1" {
			t.Errorf("%v: claim = %+v, want s1's", hdr, e.Claim)
		}
	}
}

func TestArbitrateRefusesHandsOffBeforeAClaim(t *testing.T) {
	s, _, _ := arbServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	if err := s.claims.setHandsOff("dev1", true); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, arbReq(s, arbS1), ErrCodeHandsOff)
	wantRefused(t, arbReq(s, arbS2), ErrCodeHandsOff)
}

func TestArbitrateRefusesALapsedHolderUntilItClaimsAgain(t *testing.T) {
	s, _, now := arbServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	*now = now.Add(claimLease + time.Second)
	wantRefused(t, arbReq(s, arbS1), ErrCodeClaimLapsed)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	wantAllowed(t, arbReq(s, arbS1), "dev1")
}

func TestArbitrateRenewsTheHoldersClaim(t *testing.T) {
	s, _, now := arbServer(t)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	for range 2 {
		*now = now.Add(claimLease - time.Minute)
		wantAllowed(t, arbReq(s, arbS1), "dev1")
	}
}

func TestArbitrateRefusesAnInterruptedCaller(t *testing.T) {
	s, _ := newFlagServer(t)
	s.claims = newClaimBook(nil)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	if w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil); w.Code != http.StatusOK {
		t.Fatalf("interrupt = %d %s", w.Code, w.Body)
	}
	if e := wantRefused(t, arbReq(s, arbS1), ErrCodeInterrupted); e.ID != "1" {
		t.Errorf("flag id = %q, want 1", e.ID)
	}
	// The other agent's claim is the reason that comes first.
	wantRefused(t, arbReq(s, arbS2), ErrCodeClaimed)
	serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil)
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", arbS1)
	wantAllowed(t, arbReq(s, arbS1), "dev1")
}

// arbHeld opens dev1 with a viewer that has just touched it.
func arbHeld(t *testing.T, s *Server) (*session.Session, uint64) {
	t.Helper()
	sess, err := s.mgr.Acquire(t.Context(), "dev1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	id, _ := sess.AddViewer()
	sess.HumanInput(id)
	return sess, id
}

func TestArbitrateRefusesDuringAPersonsHold(t *testing.T) {
	s, _, _ := arbServer(t)
	sess, id := arbHeld(t, s)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	w := arbReq(s, arbS1)
	if e := wantRefused(t, w, ErrCodeHumanHeld); e.RetryAfterMs <= 0 || w.Header().Get("Retry-After") == "" {
		t.Errorf("retryAfterMs = %d, Retry-After = %q; want both set", e.RetryAfterMs, w.Header().Get("Retry-After"))
	}
	if st := sess.ControlState(); st.Agent != session.AgentWaiting {
		t.Fatalf("refused: control state = %+v, want waiting", st)
	}
	sess.RemoveViewer(id)
	wantAllowed(t, arbReq(s, arbS1), "dev1")
	// Allowed is not an action, so nothing shows it driving or waiting.
	if st := sess.ControlState(); st.Agent != session.AgentIdle {
		t.Errorf("allowed: control state = %+v, want idle", st)
	}
}

// The picker and the viewer's banner show a refused agent waiting on the
// person. Its allowed retry ends that on both, no one else's does, and it is
// not listed as driving.
func TestArbitrateAllowedEndsOnlyTheCallersWait(t *testing.T) {
	s, _, _ := arbServer(t)
	sess, id := arbHeld(t, s)
	row := func() TargetInfo {
		t.Helper()
		var rows []TargetInfo
		_ = json.Unmarshal(serveOn(s, http.MethodGet, "/api/targets", "", nil).Body.Bytes(), &rows)
		r := find(rows, "dev1")
		if r == nil {
			t.Fatal("dev1 not listed")
		}
		return *r
	}
	wantRefused(t, arbReq(s, arbS1), ErrCodeHumanHeld)
	if w := row().Waiting; w == nil || w.Agent != "claude" || w.Session != "s1" {
		t.Fatalf("refused: waiting = %+v, want claude s1", w)
	}
	sess.RemoveViewer(id)
	for _, other := range []map[string]string{arbS2, {HeaderAgent: "codex", HeaderSession: "s1"}, {HeaderSession: "s1"}} {
		wantAllowed(t, arbReq(s, other), "dev1")
		if w := row().Waiting; w == nil || w.Session != "s1" {
			t.Fatalf("%v allowed: waiting = %+v, want claude s1 still", other, w)
		}
		if st := sess.ControlState(); st.Agent != session.AgentWaiting || st.AgentName != "claude" {
			t.Fatalf("%v allowed: control state = %+v, want claude waiting still", other, st)
		}
	}
	wantAllowed(t, arbReq(s, arbS1), "dev1")
	if st := sess.ControlState(); st.Agent != session.AgentIdle {
		t.Errorf("allowed: control state = %+v, want idle", st)
	}
	if r := row(); r.Waiting != nil || r.DrivenBy != "" {
		t.Errorf("allowed: waiting = %+v, drivenBy = %q, want neither", r.Waiting, r.DrivenBy)
	}

	// A caller with only a session is listed as "agent", and is matched so.
	sess, _ = s.mgr.Session("dev1")
	id, _ = sess.AddViewer()
	sess.HumanInput(id)
	noName := map[string]string{HeaderSession: "s3"}
	wantRefused(t, arbReq(s, noName), ErrCodeHumanHeld)
	sess.RemoveViewer(id)
	wantAllowed(t, arbReq(s, noName), "dev1")
	if w := row().Waiting; w != nil {
		t.Errorf("no name allowed: waiting = %+v, want none", w)
	}
}

// A running emulator's serial finds it, but the answer names its avd: id. A
// caller that compares the two takes the serial's answer as a refusal.
func TestArbitrateAnswersASerialUnderTheCanonicalID(t *testing.T) {
	s, _, _ := arbServer(t)
	adb, _ := pauseADB(t)
	attachedEmulator(s.mgr, adb, "px", "emulator-5554")
	for _, id := range []string{"emulator-5554", "avd:px"} {
		wantAllowed(t, serveOn(s, http.MethodPost, "/api/arbitrate?target="+id, "", arbS1), "avd:px")
	}
	// Claiming by the serial claims the avd: id, so it is refused either way.
	claimReq(s, http.MethodPost, "target=emulator-5554", "", arbS1)
	for _, id := range []string{"emulator-5554", "avd:px"} {
		wantRefused(t, serveOn(s, http.MethodPost, "/api/arbitrate?target="+id, "", arbS2), ErrCodeClaimed)
	}
}

// A live viewer id lets a tap through. Here it changes nothing: it neither
// passes a refusal, starts a hold, nor stands in for an agent's name.
func TestArbitrateIgnoresAViewerID(t *testing.T) {
	s, _, _ := arbServer(t)
	sess, id := arbHeld(t, s)
	viewer := strconv.FormatUint(id, 10)
	with := func(hdr map[string]string) map[string]string {
		out := map[string]string{HeaderViewer: viewer}
		for k, v := range hdr {
			out[k] = v
		}
		return out
	}
	wantRefused(t, arbReq(s, with(arbS1)), ErrCodeHumanHeld)
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	wantRefused(t, arbReq(s, with(arbS2)), ErrCodeClaimed)
	_ = s.claims.setHandsOff("dev1", true)
	wantRefused(t, arbReq(s, with(arbS1)), ErrCodeHandsOff)
	_ = s.claims.setHandsOff("dev1", false)
	if w := arbReq(s, with(nil)); w.Code != http.StatusBadRequest {
		t.Errorf("a viewer id alone = %d %s, want 400", w.Code, w.Body)
	}

	sess.RemoveViewer(id)
	idle, _ := sess.AddViewer()
	viewer = strconv.FormatUint(idle, 10)
	wantAllowed(t, arbReq(s, with(arbS1)), "dev1")
	wantAllowed(t, arbReq(s, arbS1), "dev1")
}

func TestArbitrateRefusesARequestItCannotPlace(t *testing.T) {
	s, _, _ := arbServer(t)
	long := strings.Repeat("a", agentNameMax+1)
	for name, hdr := range map[string]map[string]string{
		"no name":      nil,
		"long agent":   {HeaderAgent: long, HeaderSession: "s1"},
		"long session": {HeaderAgent: "claude", HeaderSession: long},
		"not ASCII":    {HeaderAgent: "claude", HeaderSession: "s\u00e9"},
	} {
		if w := arbReq(s, hdr); w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, w.Code, w.Body)
		}
	}
	for path, want := range map[string]int{"/api/arbitrate": http.StatusBadRequest, "/api/arbitrate?target=gone": http.StatusNotFound} {
		if w := serveOn(s, http.MethodPost, path, "", arbS1); w.Code != want {
			t.Errorf("%s = %d %s, want %d", path, w.Code, w.Body, want)
		}
	}
	if w := serveOn(s, http.MethodGet, "/api/arbitrate?target=dev1", "", arbS1); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", w.Code)
	}
}

func TestArbitrateTracesBothAnswers(t *testing.T) {
	s, _, _ := arbServer(t)
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.trace = tw
	claimReq(s, http.MethodPost, "target=dev1", "", arbS1)
	arbReq(s, arbS1)
	arbReq(s, arbS2)
	_ = tw.Close()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		_ = json.Unmarshal([]byte(line), &rec)
		if rec["kind"] == "agent" && rec["action"] == extensionAction {
			seen[rec["session"].(string)] = rec["refused"]
		}
	}
	if len(seen) != 2 || seen["s1"] != nil || seen["s2"] != ErrCodeClaimed {
		t.Errorf("traced = %v, want s1 allowed and s2 refused claimedBy", seen)
	}
}

func TestAShareCannotArbitrate(t *testing.T) {
	f := newShareFixture(t)
	for _, perm := range []string{"control", "view"} {
		sh := f.create(t, `{"target":"dev","perm":"`+perm+`","agent":true}`)
		for _, id := range []string{"dev", "other"} {
			rec := pdo(f.h, call{method: http.MethodPost, path: "/api/arbitrate?target=" + id, auth: "Bearer " + sh.AgentToken, header: arbS1})
			if !isOutsideScope(rec) {
				t.Errorf("%s share on %s = %d %s, want 403", perm, id, rec.Code, rec.Body)
			}
		}
	}
}

func TestPeerArbitrationIsTheOwners(t *testing.T) {
	p := newPair(t, true)
	ask := func(hdr ...string) *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/arbitrate?target=mini/rec", "", hdr...)
	}
	me := []string{HeaderAgent, "claude", HeaderSession, "s1"}
	wantAllowed(t, ask(me...), "mini/rec")

	// The owner's claim, with the same body the owner gives directly.
	p.owner(http.MethodPost, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")
	via := ask(me...)
	if e := wantRefused(t, via, ErrCodeClaimed); e.Claim == nil || e.Claim.Target != "mini/rec" || e.Claim.Session != "o1" {
		t.Errorf("claim = %+v, want o1's on mini/rec", e.Claim)
	}
	p.owner(http.MethodDelete, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")

	// A person at the owner. A hub viewer's id does not get past it.
	osess, _ := p.o.mgr.Session("rec")
	vid, out := osess.AddViewer()
	go func() {
		for range out {
		}
	}()
	osess.HumanInput(vid)
	hsess, ok := p.h.mgr.Session("mini/rec")
	if !ok {
		t.Fatal("no hub session")
	}
	hv, hout := hsess.AddViewer()
	go func() {
		for range hout {
		}
	}()
	via = ask(append([]string{HeaderViewer, strconv.FormatUint(hv, 10)}, me...)...)
	if e := wantRefused(t, via, ErrCodeHumanHeld); e.RetryAfterMs <= 0 || via.Header().Get("Retry-After") == "" {
		t.Errorf("humanHeld = %+v, Retry-After %q", e, via.Header().Get("Retry-After"))
	}
	osess.RemoveViewer(vid)

	// Hands-off is the owner's.
	p.owner(http.MethodPost, "/api/devices/handsoff?target=rec&on=1", "")
	wantRefused(t, ask(me...), ErrCodeHandsOff)
	p.owner(http.MethodPost, "/api/devices/handsoff?target=rec&on=0", "")

	if got := p.o.rec.taps(); len(got) != 0 {
		t.Errorf("owner taps = %v, want none", got)
	}
	if n := len(p.h.claims.list()); n != 0 {
		t.Errorf("hub book holds %d claims", n)
	}
}

// peerWithViewer is a pair whose hub has a viewer on mini/rec and a hold short
// enough to wait out. It returns the viewer's id and a call that waits until
// nobody holds the target on the hub.
func peerWithViewer(t *testing.T) (*pair, string, func()) {
	t.Helper()
	p := newPair(t, false)
	p.h.flags = newFlagStore()
	p.h.mgr.SetHumanHold(50 * time.Millisecond)
	sess, err := p.h.mgr.Acquire(t.Context(), "mini/rec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.h.mgr.Release("mini/rec") })
	id, out := sess.AddViewer()
	go func() {
		for range out {
		}
	}()
	return p, strconv.FormatUint(id, 10), func() {
		t.Helper()
		eventually(t, "the hub's hold ran out", func() bool { return !sess.ControlState().Held })
	}
}

// endedInterrupt posts an interrupt on mini/rec at the hub as its viewer, ends
// it, waits out the hold and returns the flag's id.
func endedInterrupt(t *testing.T, p *pair, viewer, body string, free func()) string {
	t.Helper()
	w := p.hub(http.MethodPost, "/api/flags?target=mini/rec", body, HeaderViewer, viewer)
	var f struct {
		ID uint64 `json:"id"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &f) != nil || f.ID == 0 {
		t.Fatalf("interrupt = %d %s", w.Code, w.Body)
	}
	id := strconv.FormatUint(f.ID, 10)
	if w := p.hub(http.MethodPost, "/api/flags/end?id="+id, "", HeaderViewer, viewer); w.Code != http.StatusOK {
		t.Fatalf("end = %d %s", w.Code, w.Body)
	}
	free()
	return id
}

// The hub keeps the interrupts raised on it, and the owner never hears of
// them. Once the person's hold ran out, nothing else stops the agent.
func TestPeerActionsWaitForTheHubsInterruptToBeRead(t *testing.T) {
	p, viewer, free := peerWithViewer(t)
	me := []string{HeaderAgent, "claude", HeaderSession, "s1"}
	tap := func(hdr ...string) *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/input?target=mini/rec", tapBody, hdr...)
	}
	ask := func() *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/arbitrate?target=mini/rec", "", me...)
	}
	id := endedInterrupt(t, p, viewer, `{"kind":"interrupt"}`, free)

	stopped := func(when string) {
		t.Helper()
		for name, w := range map[string]*httptest.ResponseRecorder{"tap": tap(me...), "arbitrate": ask()} {
			if e := errBody(t, w); w.Code != http.StatusConflict || e.Code != ErrCodeInterrupted || e.ID != id {
				t.Errorf("%s: %s = %d %s, want 409 interrupted by %s", when, name, w.Code, w.Body, id)
			}
		}
		if got := p.o.rec.taps(); len(got) != 0 {
			t.Fatalf("%s: owner taps = %v, want none", when, got)
		}
	}
	stopped("ended, unread")
	// The person's own app reading it is not the agent reading it.
	p.hub(http.MethodGet, "/api/flags?id="+id, "", HeaderViewer, viewer)
	stopped("read by the person")

	// Pointing moves nothing, and the person is not the one stopped.
	if w := p.hub(http.MethodPost, "/api/input?target=mini/rec", `{"action":"move","x":1,"y":2}`, me...); errBody(t, w).Code == ErrCodeInterrupted {
		t.Errorf("move = %d %s, want no interrupt", w.Code, w.Body)
	}
	if w := tap(HeaderViewer, viewer); w.Code != http.StatusOK {
		t.Errorf("the person's tap = %d %s", w.Code, w.Body)
	}
	free()

	if w := p.hub(http.MethodGet, "/api/flags?id="+id, "", me...); w.Code != http.StatusOK {
		t.Fatalf("read = %d %s", w.Code, w.Body)
	}
	// The person's tap holds the owner too, through this hub's relay viewer.
	osess, _ := p.o.mgr.Session("rec")
	if _, err := osess.ReleaseHold(osess.ControlState().Holder); err != nil {
		t.Fatal(err)
	}
	wantAllowed(t, ask(), "mini/rec")
	if w := tap(me...); w.Code != http.StatusOK {
		t.Errorf("tap after reading = %d %s", w.Code, w.Body)
	}
}

// An interrupt sent to one session stops that one, on another server's target
// as on this one's, and the owner's own refusals still come through.
func TestPeerInterruptStopsTheSessionItNames(t *testing.T) {
	p, viewer, free := peerWithViewer(t)
	ask := func(session string) *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/arbitrate?target=mini/rec", "", HeaderAgent, "claude", HeaderSession, session)
	}
	id := endedInterrupt(t, p, viewer, `{"kind":"interrupt","to":{"agent":"claude","session":"s2"}}`, free)
	if e := wantRefused(t, ask("s2"), ErrCodeInterrupted); e.ID != id {
		t.Errorf("flag id = %q, want %s", e.ID, id)
	}
	wantAllowed(t, ask("s1"), "mini/rec")

	p.owner(http.MethodPost, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")
	wantRefused(t, ask("s1"), ErrCodeClaimed)
	p.owner(http.MethodDelete, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")
	p.owner(http.MethodPost, "/api/devices/handsoff?target=rec&on=1", "")
	wantRefused(t, ask("s1"), ErrCodeHandsOff)
}

// A person at the hub makes the agent wait there. The hub's hold running out
// does not end that wait while the owner still refuses the agent. Only the
// owner's allowed answer does, in the hub's book and on its viewers' banner.
func TestPeerWaitEndsOnlyOnTheOwnersAllowedAnswer(t *testing.T) {
	p, viewer, free := peerWithViewer(t)
	sess, ok := p.h.mgr.Session("mini/rec")
	if !ok {
		t.Fatal("no hub session")
	}
	ask := func() *httptest.ResponseRecorder {
		return p.hub(http.MethodPost, "/api/arbitrate?target=mini/rec", "", HeaderAgent, "claude", HeaderSession, "s1")
	}
	// The hub's row for a peer target is the owner's, so the hub's own wait is
	// read from its book.
	wantWait := func(when string, want bool) {
		t.Helper()
		p.h.claims.mu.Lock()
		w, booked := p.h.claims.waiting["mini/rec"]
		p.h.claims.mu.Unlock()
		if booked != want || (want && (w.agent != "claude" || w.session != "s1")) {
			t.Errorf("%s: book waiting = %+v (%v), want claude s1 waiting %v", when, w, booked, want)
		}
		state := session.AgentIdle
		if want {
			state = session.AgentWaiting
		}
		if st := sess.ControlState(); st.Agent != state || (want && st.AgentName != "claude") {
			t.Errorf("%s: control state = %+v, want %s", when, st, state)
		}
	}

	id, err := strconv.ParseUint(viewer, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	sess.HumanInput(id)
	wantRefused(t, ask(), ErrCodeHumanHeld)
	wantWait("held at the hub", true)
	free()
	wantWait("hold ran out", true)

	p.owner(http.MethodPost, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")
	wantRefused(t, ask(), ErrCodeClaimed)
	wantWait("claimed at the owner", true)
	p.owner(http.MethodDelete, "/api/claims?target=rec", "", HeaderAgent, "claude", HeaderSession, "o1")

	wantAllowed(t, ask(), "mini/rec")
	wantWait("allowed by the owner", false)
}

func TestPeerArbitrationWithTheOwnerDownIsNot200(t *testing.T) {
	p := newPair(t, false)
	p.o.ts.CloseClientConnections()
	p.o.ts.Close()
	w := p.hub(http.MethodPost, "/api/arbitrate?target=mini/rec", "", HeaderAgent, "claude")
	if w.Code != http.StatusBadGateway || errBody(t, w).Code != ErrCodeServerDown {
		t.Fatalf("arbitrate = %d %s, want 502 %s", w.Code, w.Body, ErrCodeServerDown)
	}
}

// Only the owner's own allowed answer is a 200. A success that is not this
// route's answer is a 502. A refusal keeps its status and Retry-After, and is
// loupe's error JSON even when the owner's was not. Only the 200 ends a wait
// the caller has on the hub.
func TestPeerArbitrationNeedsTheOwnersAnswer(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   int
	}{
		{http.StatusOK, `{"target":"rec","allowed":true}`, http.StatusOK},
		{http.StatusOK, `{"target":"rec","allowed":false}`, http.StatusBadGateway},
		{http.StatusOK, `{"target":"other","allowed":true}`, http.StatusBadGateway},
		{http.StatusOK, `{"ok":true}`, http.StatusBadGateway},
		{http.StatusOK, `<!doctype html>`, http.StatusBadGateway},
		{http.StatusNoContent, ``, http.StatusBadGateway},
		{http.StatusNotFound, "404 page not found\n", http.StatusNotFound},
		{http.StatusServiceUnavailable, `{"error":"later"}`, http.StatusServiceUnavailable},
		{http.StatusServiceUnavailable, `<h1>later</h1>`, http.StatusServiceUnavailable},
		{http.StatusTooManyRequests, `{"ok":false}`, http.StatusTooManyRequests},
		{http.StatusInternalServerError, `null`, http.StatusInternalServerError},
		{http.StatusInternalServerError, ``, http.StatusInternalServerError},
	} {
		s, _, _ := arbServer(t)
		var sent target.PeerRequest
		s.mgr.targets["mini/rec"] = target.NewPeerTarget("mini", "rec", target.KindDevice, "Rec", nil,
			func(_ context.Context, _ string, req target.PeerRequest) (*target.PeerResponse, error) {
				sent = req
				if tc.status >= 300 {
					return nil, &target.PeerError{Status: tc.status, Body: []byte(tc.body), ContentType: "text/plain", RetryAfter: "7"}
				}
				return &target.PeerResponse{Status: tc.status, Body: []byte(tc.body)}, nil
			})
		s.claims.refusedAgent("mini/rec", "claude", "s1", ErrCodeHumanHeld)
		w := serveOn(s, http.MethodPost, "/api/arbitrate?target=mini/rec", "",
			map[string]string{HeaderAgent: "claude", HeaderSession: "s1", HeaderViewer: "7"})
		if w.Code != tc.want {
			t.Errorf("owner %d %s: arbitrate = %d %s, want %d", tc.status, tc.body, w.Code, w.Body, tc.want)
		}
		if _, waits := s.claims.waiting["mini/rec"]; waits != (tc.want != http.StatusOK) {
			t.Errorf("owner %d %s: still waiting = %v", tc.status, tc.body, waits)
		}
		if w.Code >= 300 {
			e := errBody(t, w)
			if e.Error == "" || w.Header().Get("Content-Type") != "application/json" || strings.Contains(e.Error, "<h1>") {
				t.Errorf("owner %d %s: refusal = %q %s, want loupe's error JSON", tc.status, tc.body, w.Header().Get("Content-Type"), w.Body)
			}
			if tc.body == `{"error":"later"}` && w.Body.String() != tc.body {
				t.Errorf("owner's error = %s, want it unchanged", w.Body)
			}
			if tc.status >= 300 && w.Header().Get("Retry-After") != "7" {
				t.Errorf("owner %d %s: Retry-After = %q, want 7", tc.status, tc.body, w.Header().Get("Retry-After"))
			}
		}
		if sent.Header.Get(HeaderAgent) != "claude" || sent.Header.Get(HeaderSession) != "s1" || sent.Header.Get(HeaderViewer) != "" {
			t.Errorf("forwarded headers = %v, want the agent and session alone", sent.Header)
		}
	}
}

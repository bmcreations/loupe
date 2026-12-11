package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	imgpng "image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// flagTarget can be screenshotted, inspected and sized, as a device can.
type flagTarget struct {
	screenshotTarget
	ui *target.UI
}

func (f *flagTarget) Inspect(ctx context.Context) (*target.UI, error)  { return f.ui, nil }
func (f *flagTarget) ScreenSize(ctx context.Context) (int, int, error) { return 100, 200, nil }

func whitePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var b bytes.Buffer
	if err := imgpng.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newFlagServer(t *testing.T) (*Server, *flagTarget) {
	t.Helper()
	f := &flagTarget{
		screenshotTarget: screenshotTarget{id: "dev1", png: whitePNG(t, 100, 200)},
		ui: &target.UI{Width: 100, Height: 200, Root: &target.Node{
			Text: "Send", Clickable: true, Bounds: [4]int{10, 20, 90, 60},
		}},
	}
	m := NewManager(target.Options{})
	m.Register(f)
	s := &Server{mgr: m, token: "secret", flags: newFlagStore()}
	// A session that drove dev1, so a flag with no to has someone to go to
	// instead of the toRequired 409. Tests of the pick start from a fresh store.
	s.flags.saw("claude", "test", "dev1")
	return s, f
}

func decodeFlag(t *testing.T, body []byte) Flag {
	t.Helper()
	var f Flag
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return f
}

func TestFlagKeepsTheScreenAndTheRegionInDevicePixels(t *testing.T) {
	s, _ := newFlagServer(t)
	w := serveOn(s, http.MethodPost, "/api/flags?target=dev1",
		`{"note":"the badge is clipped","region":[0.1,0.25,0.5,0.5]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	f := decodeFlag(t, w.Body.Bytes())
	if f.ID != 1 || f.Target != "dev1" || f.Note != "the badge is clipped" || f.Watching {
		t.Errorf("flag = %+v", f)
	}
	if f.Region == nil || *f.Region != (FlagRect{X: 10, Y: 50, Width: 40, Height: 50}) {
		t.Errorf("region = %+v, want 10,50 40x50", f.Region)
	}
	// The screen is captured after the post answers; reading the flag waits
	// for it.
	f = decodeFlag(t, serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil).Body.Bytes())
	if len(f.Start.UI) != 1 || f.Start.UI[0].Text != "Send" {
		t.Errorf("ui = %+v", f.Start.UI)
	}
	if f.Start.Screenshot != "/api/flags/shot?id=1&which=start" {
		t.Fatalf("screenshot = %q", f.Start.Screenshot)
	}

	shot := serveOn(s, http.MethodGet, f.Start.Screenshot, "", nil)
	if shot.Code != http.StatusOK || shot.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("shot status = %d, type %q", shot.Code, shot.Header().Get("Content-Type"))
	}
	img, err := imgpng.Decode(bytes.NewReader(shot.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	// The region's top-left corner is outlined; the middle of the screen is not.
	if r, g, _, _ := img.At(10, 50).RGBA(); r>>8 != 0xff || g>>8 == 0xff {
		t.Errorf("corner of the region is %v, want red", img.At(10, 50))
	}
	if c := color.RGBAModel.Convert(img.At(30, 70)).(color.RGBA); c.G != 0xff {
		t.Errorf("inside the region is %v, want white", c)
	}
}

func TestFlagRefusesABadRegion(t *testing.T) {
	s, _ := newFlagServer(t)
	for _, body := range []string{
		`{"region":[0.5,0.5,0.1,0.9]}`,
		`{"region":[0,0,1]}`,
		`{"region":[0,0,1.5,1]}`,
	} {
		if w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", body, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", body, w.Code)
		}
	}
}

func TestFlagListLeavesOutTheTreeAndFiltersByRevision(t *testing.T) {
	s, _ := newFlagServer(t)
	// Each flag is revised twice: stored, then its screen captured. Reading
	// one waits for its capture, so flag 1's revisions come before flag 2's.
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"one"}`, nil)
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"two"}`, nil)
	serveOn(s, http.MethodGet, "/api/flags?id=2", "", nil)

	var list FlagsResponse
	w := serveOn(s, http.MethodGet, "/api/flags?after=2", "", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Rev != 4 || len(list.Flags) != 1 || list.Flags[0].Note != "two" || list.Flags[0].Start.UI != nil {
		t.Errorf("list = %+v", list)
	}

	one := decodeFlag(t, serveOn(s, http.MethodGet, "/api/flags?id=1", "", nil).Body.Bytes())
	if one.Note != "one" || len(one.Start.UI) != 1 {
		t.Errorf("flag 1 = %+v", one)
	}
}

func TestFlagWaitWakesOnANewFlag(t *testing.T) {
	s, _ := newFlagServer(t)
	done := make(chan FlagsResponse, 1)
	go func() {
		var list FlagsResponse
		w := serveOn(s, http.MethodGet, "/api/flags?after=0&waitMs=5000", "", nil)
		json.Unmarshal(w.Body.Bytes(), &list)
		done <- list
	}()
	time.Sleep(50 * time.Millisecond)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"now"}`, nil)
	select {
	case list := <-done:
		if len(list.Flags) != 1 || list.Flags[0].Note != "now" {
			t.Errorf("woke with %+v", list)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait did not wake")
	}
}

func TestFlagWatchEndsWithASecondScreen(t *testing.T) {
	s, _ := newFlagServer(t)
	f := decodeFlag(t, serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"watch":true}`, nil).Body.Bytes())
	if !f.Watching || f.End != nil {
		t.Fatalf("flag = %+v, want watching", f)
	}
	w := serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("end status = %d: %s", w.Code, w.Body)
	}
	f = decodeFlag(t, w.Body.Bytes())
	// Revisions: stored, start captured (the end waits for it), ended.
	if f.Watching || f.End == nil || f.End.Screenshot != "/api/flags/shot?id=1&which=end" || f.Rev != 3 {
		t.Errorf("ended flag = %+v", f)
	}
	// Ending again changes nothing.
	again := decodeFlag(t, serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil).Body.Bytes())
	if again.Rev != 3 {
		t.Errorf("second end moved rev to %d", again.Rev)
	}
}

func TestFlagStoreKeepsTheNewest(t *testing.T) {
	st := newFlagStore()
	for range maxFlags + 3 {
		st.add(&storedFlag{}, nil)
	}
	list := st.list(0, "")
	if len(list.Flags) != maxFlags || list.Flags[0].ID != 4 {
		t.Errorf("kept %d flags, oldest %d", len(list.Flags), list.Flags[0].ID)
	}
}

func deleteFlags(t *testing.T, s *Server, query string, wantStatus int) []byte {
	t.Helper()
	w := serveOn(s, http.MethodDelete, "/api/flags"+query, "", nil)
	if w.Code != wantStatus {
		t.Fatalf("DELETE /api/flags%s = %d, want %d: %s", query, w.Code, wantStatus, w.Body)
	}
	return w.Body.Bytes()
}

func flagIDs(t *testing.T, s *Server) []uint64 {
	t.Helper()
	var list FlagsResponse
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags", "", nil).Body.Bytes(), &list)
	ids := []uint64{}
	for _, f := range list.Flags {
		ids = append(ids, f.ID)
	}
	return ids
}

func TestDeleteFlagByIDRemovesOnlyThatFlag(t *testing.T) {
	s, _ := newFlagServer(t)
	for range 3 {
		serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
	}
	var got DeleteFlagsResponse
	json.Unmarshal(deleteFlags(t, s, "?id=2", http.StatusOK), &got)
	if got.Deleted != 1 {
		t.Errorf("deleted = %d, want 1", got.Deleted)
	}
	if ids := flagIDs(t, s); len(ids) != 2 || ids[0] != 1 || ids[1] != 3 {
		t.Errorf("flags left = %v, want [1 3]", ids)
	}
	if w := serveOn(s, http.MethodGet, "/api/flags?id=2", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("GET of the deleted flag = %d, want 404", w.Code)
	}
	// Deleting it again is a 404, as reading it is.
	body := deleteFlags(t, s, "?id=2", http.StatusNotFound)
	var e ErrorResponse
	json.Unmarshal(body, &e)
	if e.Error != fmt.Sprintf("no flag 2; the server keeps the last %d", maxFlags) {
		t.Errorf("error = %q", e.Error)
	}
	deleteFlags(t, s, "?id=99", http.StatusNotFound)
}

func TestDeleteFlagsByTargetLeavesOtherTargets(t *testing.T) {
	s, _ := newFlagServer(t)
	other := &flagTarget{screenshotTarget: screenshotTarget{id: "dev2", png: whitePNG(t, 100, 200)}, ui: &target.UI{Width: 100, Height: 200, Root: &target.Node{}}}
	s.mgr.Register(other)
	s.flags.saw("claude", "test2", "dev2")
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev2", `{}`, nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)

	var got DeleteFlagsResponse
	json.Unmarshal(deleteFlags(t, s, "?target=dev1", http.StatusOK), &got)
	if got.Deleted != 2 {
		t.Errorf("deleted = %d, want 2", got.Deleted)
	}
	if ids := flagIDs(t, s); len(ids) != 1 || ids[0] != 2 {
		t.Errorf("flags left = %v, want [2]", ids)
	}
	// A target with no flags is not an error: nothing to clear.
	json.Unmarshal(deleteFlags(t, s, "?target=dev1", http.StatusOK), &got)
	if got.Deleted != 0 {
		t.Errorf("second delete = %d, want 0", got.Deleted)
	}
	json.Unmarshal(deleteFlags(t, s, "?target=nope", http.StatusOK), &got)
	if got.Deleted != 0 {
		t.Errorf("unknown target = %d, want 0", got.Deleted)
	}
}

func TestDeleteFlagsRefusesBadQueries(t *testing.T) {
	s, _ := newFlagServer(t)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
	deleteFlags(t, s, "", http.StatusBadRequest)
	deleteFlags(t, s, "?id=abc", http.StatusBadRequest)
	deleteFlags(t, s, "?id=-1", http.StatusBadRequest)
	// Both given is ambiguous, so it is refused and nothing is deleted.
	deleteFlags(t, s, "?id=1&target=dev1", http.StatusBadRequest)
	if ids := flagIDs(t, s); len(ids) != 1 {
		t.Errorf("flags left = %v, want the one flag untouched", ids)
	}
}

// An agent holding the token must not clear a person's stop without reading
// it, so deleting an unread interrupt is refused and nothing goes, whether it
// is still open, ended, or read only by an agent it does not stop. Presence
// is checked with the list and the gate with mayAct: a GET by id would be a
// read.
func TestDeletingAnUnreadInterruptIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(s *Server)
	}{
		{"open", func(s *Server) {}},
		{"ended", func(s *Server) {
			serveOn(s, http.MethodPost, "/api/flags/end?id=2", "", nil)
		}},
		{"read by another session", func(s *Server) {
			serveOn(s, http.MethodPost, "/api/flags/end?id=2", "", nil)
			serveOn(s, http.MethodGet, "/api/flags?id=2", "", map[string]string{HeaderAgent: "claude", HeaderSession: "s2"})
		}},
	} {
		for _, q := range []string{"?id=2", "?target=dev1"} {
			s, _ := newFlagServer(t)
			s.claims = newClaimBook(nil)
			if _, refused, _ := s.claims.take("dev1", "claude", "s1", ""); refused != nil {
				t.Fatalf("claim refused: %+v", refused)
			}
			holder := inputCaller{agent: "claude", session: "s1"}
			req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
			serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
			serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
			tc.setup(s)

			var e ErrorResponse
			json.Unmarshal(deleteFlags(t, s, q, http.StatusConflict), &e)
			if e.Code != "unreadInterrupt" || e.ID != "2" {
				t.Errorf("%s %s: refusal = %+v, want code unreadInterrupt naming flag 2", tc.name, q, e)
			}
			if !strings.Contains(e.Error, "GET /api/flags?id=2") {
				t.Errorf("%s %s: error %q does not say to read flag 2 first", tc.name, q, e.Error)
			}
			if ids := flagIDs(t, s); len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
				t.Errorf("%s %s: flags left = %v, want [1 2]: a refused delete removes nothing", tc.name, q, ids)
			}
			if r := s.mayAct(req, "dev1", "tap", holder); r == nil || r.Code != ErrCodeInterrupted {
				t.Errorf("%s %s: tap after the refused delete = %+v, want still interrupted", tc.name, q, r)
			}
		}
	}
}

func TestDeletingAReadInterruptSucceeds(t *testing.T) {
	for _, tc := range []struct {
		q    string
		want int
	}{{"?id=2", 1}, {"?target=dev1", 2}} {
		s, _ := newFlagServer(t)
		req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
		caller := inputCaller{agent: "claude", session: "s1"}
		serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
		serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
		serveOn(s, http.MethodPost, "/api/flags/end?id=2", "", nil)
		serveOn(s, http.MethodGet, "/api/flags?id=2", "", map[string]string{HeaderAgent: "claude", HeaderSession: "s1"})
		if r := s.mayAct(req, "dev1", "tap", caller); r != nil {
			t.Fatalf("%s: tap after reading the interrupt = %+v, want allowed", tc.q, r)
		}

		var got DeleteFlagsResponse
		json.Unmarshal(deleteFlags(t, s, tc.q, http.StatusOK), &got)
		if got.Deleted != tc.want {
			t.Errorf("%s: deleted = %d, want %d", tc.q, got.Deleted, tc.want)
		}
		if r := s.mayAct(req, "dev1", "tap", caller); r != nil {
			t.Errorf("%s: tap after the delete = %+v, want allowed", tc.q, r)
		}
	}
}

func TestDeletingAFlagLeavesAnotherTargetsInterrupt(t *testing.T) {
	s, _ := newFlagServer(t)
	other := &flagTarget{screenshotTarget: screenshotTarget{id: "dev2", png: whitePNG(t, 100, 200)}, ui: &target.UI{Width: 100, Height: 200, Root: &target.Node{}}}
	s.mgr.Register(other)
	serveOn(s, http.MethodPost, "/api/flags?target=dev2", `{"kind":"interrupt"}`, nil)
	deleteFlags(t, s, "?target=dev1", http.StatusOK)
	if _, held := s.flags.interrupted("dev2", ""); !held {
		t.Error("deleting dev1's flags lifted dev2's interrupt")
	}
}

func TestDeleteFlagDoesNotWakeOrFeedAWaiter(t *testing.T) {
	s, _ := newFlagServer(t)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"old"}`, nil)
	// The post answers before the screen capture lands, and the capture
	// revises the flag again. Wait for it, or it can land after the snapshot
	// below and answer the waiter with the old flag.
	s.flags.awaitStart(context.Background(), 1, 5*time.Second)
	var list FlagsResponse
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags", "", nil).Body.Bytes(), &list)

	done := make(chan FlagsResponse, 1)
	go func() {
		var got FlagsResponse
		w := serveOn(s, http.MethodGet, fmt.Sprintf("/api/flags?after=%d&waitMs=5000", list.Rev), "", nil)
		json.Unmarshal(w.Body.Bytes(), &got)
		done <- got
	}()
	// Delete only once the long poll is waiting, so the delete lands on a
	// live waiter rather than before it starts.
	deadline := time.Now().Add(5 * time.Second)
	for s.flags.waiters.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the long poll never registered as a waiter")
		}
		time.Sleep(time.Millisecond)
	}
	s.flags.mu.Lock()
	before := s.flags.changed
	s.flags.mu.Unlock()
	deleteFlags(t, s, "?id=1", http.StatusOK)
	// A woken waiter loops straight back into waiting on the replacement
	// channel, so neither the waiter count nor done shows a wake. The change
	// channel does: a delete that woke the waiter closed it and swapped in a
	// new one. The waiter is parked on that channel, so while it is still
	// open and still current, nothing woke it, and a wake that did not close
	// it could not have reached the waiter at all.
	s.flags.mu.Lock()
	after := s.flags.changed
	s.flags.mu.Unlock()
	if after != before {
		t.Fatal("delete replaced the change channel, which wakes every waiter")
	}
	select {
	case <-before:
		t.Fatal("delete closed the change channel, which wakes every waiter")
	default:
	}
	if n := s.flags.waiters.Load(); n != 1 {
		t.Fatalf("waiters after the delete = %d, want the long poll still waiting", n)
	}
	select {
	case got := <-done:
		t.Fatalf("waiter answered %+v on a delete, want it still blocked", got)
	default:
	}
	// The new flag's answer is the first the waiter gives.
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"new"}`, nil)
	select {
	case got := <-done:
		if len(got.Flags) != 1 || got.Flags[0].Note != "new" {
			t.Errorf("waiter got %+v, want only the new flag", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not wake on a new flag after a delete")
	}
}

func TestDeletingAWatchingFlagStopsItsTimerAndEnd(t *testing.T) {
	s, _ := newFlagServer(t)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"watch":true}`, nil)
	deleteFlags(t, s, "?id=1", http.StatusOK)
	if w := serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("end of a deleted flag = %d, want 404", w.Code)
	}
	if ids := flagIDs(t, s); len(ids) != 0 {
		t.Errorf("flags = %v, want none", ids)
	}
}

// pausingTarget parks its next Inspect once armed, so a test can act while
// endFlag captures the end screen without the store's lock.
type pausingTarget struct {
	*flagTarget
	armed   atomic.Bool
	reached chan struct{}
	resume  chan struct{}
}

func (p *pausingTarget) Inspect(ctx context.Context) (*target.UI, error) {
	if p.armed.CompareAndSwap(true, false) {
		close(p.reached)
		<-p.resume
	}
	return p.flagTarget.Inspect(ctx)
}

func TestDeletingAFlagWhileItEndsAnswers404(t *testing.T) {
	_, ft := newFlagServer(t)
	p := &pausingTarget{flagTarget: ft, reached: make(chan struct{}), resume: make(chan struct{})}
	m := NewManager(target.Options{})
	m.Register(p)
	s := &Server{mgr: m, token: "secret", flags: newFlagStore()}
	s.flags.saw("claude", "test", "dev1")

	if w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"watch":true}`, nil); w.Code != http.StatusOK {
		t.Fatalf("post = %d: %s", w.Code, w.Body)
	}
	p.armed.Store(true)
	code := make(chan int, 1)
	go func() {
		code <- serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil).Code
	}()
	<-p.reached
	deleteFlags(t, s, "?id=1", http.StatusOK)
	close(p.resume)
	if c := <-code; c != http.StatusNotFound {
		t.Errorf("end of a flag deleted mid-capture = %d, want 404", c)
	}
}

func TestFlagListenersAreTheSessionsWaiting(t *testing.T) {
	s, _ := newFlagServer(t)
	s.claims = newClaimBook(func(map[string]any) {})
	old := listenerGrace
	listenerGrace = 0
	defer func() { listenerGrace = old }()

	serveOn(s, http.MethodPost, "/api/claims?target=dev1", "", map[string]string{HeaderAgent: "claude", HeaderSession: "a"})
	done := make(chan struct{})
	for _, sess := range []string{"a", "b"} {
		go func() {
			serveOn(s, http.MethodGet, "/api/flags?after=0&waitMs=5000", "", map[string]string{HeaderAgent: "claude", HeaderSession: sess})
			done <- struct{}{}
		}()
	}
	// A plain list is not listening.
	serveOn(s, http.MethodGet, "/api/flags", "", map[string]string{HeaderAgent: "claude", HeaderSession: "c"})
	time.Sleep(50 * time.Millisecond)

	var got FlagListenersResponse
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags/listeners?target=dev1", "", nil).Body.Bytes(), &got)
	want := []FlagListener{{Agent: "claude", Session: "a", Holds: true}, {Agent: "claude", Session: "b"}}
	if got.ClaimedBy != "claude" || len(got.Listeners) != 2 || got.Listeners[0] != want[0] || got.Listeners[1] != want[1] {
		t.Errorf("listeners = %+v, want %+v claimed by claude", got, want)
	}
	if got.Holder == nil || *got.Holder != (FlagRecipient{Agent: "claude", Session: "a"}) {
		t.Errorf("holder = %+v, want claude session a", got.Holder)
	}

	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{}`, nil)
	<-done
	<-done
	got = FlagListenersResponse{}
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags/listeners", "", nil).Body.Bytes(), &got)
	if len(got.Listeners) != 0 {
		t.Errorf("after the polls answered, listeners = %+v", got.Listeners)
	}
}

func TestAnInterruptStopsTheHolderUntilItReadsTheEnd(t *testing.T) {
	s, _ := newFlagServer(t)
	s.claims = newClaimBook(nil)
	if _, refused, _ := s.claims.take("dev1", "claude", "s1", ""); refused != nil {
		t.Fatalf("claim refused: %+v", refused)
	}
	holder := inputCaller{agent: "claude", session: "s1"}
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)

	w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	f := decodeFlag(t, w.Body.Bytes())
	if f.Kind != FlagInterrupt || !f.Watching {
		t.Fatalf("flag = %+v, want an open interrupt", f)
	}
	refused := s.mayAct(req, "dev1", "tap", holder)
	if refused == nil || refused.Code != ErrCodeInterrupted || refused.ID != "1" {
		t.Fatalf("holder's tap = %+v, want interrupted by flag 1", refused)
	}
	if r := s.mayAct(req, "dev1", "move", holder); r != nil {
		t.Errorf("pointing was refused: %+v", r)
	}

	// Read mid-interrupt: the end screen is not in yet, so it still stops.
	hdr := map[string]string{HeaderAgent: "claude", HeaderSession: "s1"}
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", hdr)
	if r := s.mayAct(req, "dev1", "tap", holder); r == nil || r.Code != ErrCodeInterrupted {
		t.Fatalf("after a read mid-interrupt, tap = %+v; want still interrupted", r)
	}

	w = serveOn(s, http.MethodPost, "/api/flags/end?id=1", `{"note":"wrong chat opened","region":[0,0,0.5,0.5]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("end status = %d: %s", w.Code, w.Body)
	}
	f = decodeFlag(t, w.Body.Bytes())
	if f.Watching || f.End == nil || f.Note != "wrong chat opened" || f.Region == nil || f.Region.Width != 50 {
		t.Fatalf("ended flag = %+v, want the note and region from the end", f)
	}

	// Another session's read lifts nothing.
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", map[string]string{HeaderAgent: "claude", HeaderSession: "s2"})
	if r := s.mayAct(req, "dev1", "tap", holder); r == nil || r.Code != ErrCodeInterrupted {
		t.Fatalf("after another session read it, tap = %+v; want still interrupted", r)
	}
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", hdr)
	if r := s.mayAct(req, "dev1", "tap", holder); r != nil {
		t.Fatalf("after the holder read it, tap = %+v; want allowed", r)
	}
}

func TestAnUnclaimedInterruptStopsEveryAgent(t *testing.T) {
	s, _ := newFlagServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil)
	for _, c := range []inputCaller{{agent: "claude", session: "a"}, {agent: "codex"}} {
		if r := s.mayAct(req, "dev1", "tap", c); r == nil || r.Code != ErrCodeInterrupted {
			t.Errorf("%+v: tap = %+v, want interrupted", c, r)
		}
	}
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", map[string]string{HeaderAgent: "codex"})
	if r := s.mayAct(req, "dev1", "tap", inputCaller{agent: "claude", session: "a"}); r != nil {
		t.Errorf("once one agent read it, tap = %+v; want allowed", r)
	}
}

func TestAViewersReadLeavesAnInterruptInPlace(t *testing.T) {
	s, _ := newFlagServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil)
	serveOn(s, http.MethodGet, "/api/flags?id=1", "", map[string]string{HeaderViewer: "7"})
	if r := s.mayAct(req, "dev1", "tap", inputCaller{agent: "codex"}); r == nil || r.Code != ErrCodeInterrupted {
		t.Errorf("after the person's app read it, tap = %+v; want interrupted", r)
	}
}

func TestFlagRefusesAnUnknownKind(t *testing.T) {
	s, _ := newFlagServer(t)
	if w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"panic"}`, nil); w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestAnInterruptSentToASessionStopsOnlyThatSession(t *testing.T) {
	s, _ := newFlagServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
	w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt","to":{"agent":"codex","session":"s2"}}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if f := decodeFlag(t, w.Body.Bytes()); f.To == nil || f.To.Session != "s2" {
		t.Fatalf("flag.to = %+v, want session s2", f.To)
	}
	if r := s.mayAct(req, "dev1", "tap", inputCaller{agent: "codex", session: "s2"}); r == nil || r.Code != ErrCodeInterrupted {
		t.Errorf("recipient's tap = %+v, want interrupted", r)
	}
	if r := s.mayAct(req, "dev1", "tap", inputCaller{agent: "claude", session: "s1"}); r != nil && r.Code == ErrCodeInterrupted {
		t.Errorf("other session's tap = %+v; the interrupt was sent to s2", r)
	}
}

func TestFlagRefusesAnEmptyRecipient(t *testing.T) {
	s, _ := newFlagServer(t)
	if w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"to":{}}`, nil); w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestAnInterruptsEndCanPickTheSessionItStops(t *testing.T) {
	s, _ := newFlagServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	a, b := inputCaller{agent: "claude", session: "a"}, inputCaller{agent: "claude", session: "b"}
	if r := s.mayAct(req, "dev1", "tap", b); r == nil || r.Code != ErrCodeInterrupted {
		t.Fatalf("before the pick, b's tap = %+v; want interrupted, as every agent is", r)
	}
	w := serveOn(s, http.MethodPost, "/api/flags/end?id=1", `{"note":"you, a","to":{"agent":"claude","session":"a"}}`, nil)
	if f := decodeFlag(t, w.Body.Bytes()); f.To == nil || f.To.Session != "a" {
		t.Fatalf("ended flag.to = %+v, want session a", f.To)
	}
	if r := s.mayAct(req, "dev1", "tap", b); r != nil && r.Code == ErrCodeInterrupted {
		t.Errorf("after picking a, b's tap = %+v; want b let go", r)
	}
	if r := s.mayAct(req, "dev1", "tap", a); r == nil || r.Code != ErrCodeInterrupted {
		t.Errorf("a's tap = %+v, want interrupted until it reads", r)
	}
}

func TestFlagListenersOfferSessionsThatDriveWithoutWaiting(t *testing.T) {
	s, _ := newFlagServer(t)
	s.claims = newClaimBook(func(map[string]any) {})
	serveOn(s, http.MethodPost, "/api/claims?target=dev1", "", map[string]string{HeaderAgent: "claude", HeaderSession: "a"})
	serveOn(s, http.MethodGet, "/api/flags/shot?id=0", "", nil) // not an agent call: no headers
	s.flags.saw("claude", "b", "dev1")

	var got FlagListenersResponse
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags/listeners?target=dev1", "", nil).Body.Bytes(), &got)
	if len(got.Listeners) != 0 {
		t.Errorf("listeners = %+v, want none: nobody waits on flags", got.Listeners)
	}
	byKey := map[string]FlagListener{}
	for _, a := range got.Active {
		byKey[a.Session] = a
	}
	if a, ok := byKey["a"]; !ok || !a.Holds || a.Target != "dev1" {
		t.Errorf("active a = %+v, want the holder, seen on dev1 when it claimed", a)
	}
	if b, ok := byKey["b"]; !ok || b.Holds {
		t.Errorf("active b = %+v, want listed, not holding", b)
	}
}

func TestAFlagSentToNobodyGoesToOneSession(t *testing.T) {
	claude := func(sess string) *FlagRecipient { return &FlagRecipient{Agent: "claude", Session: sess} }
	cases := []struct {
		name   string
		setup  func(s *Server)
		body   string
		poster map[string]string
		want   *FlagRecipient
	}{
		{"the holder, over listeners", func(s *Server) {
			s.claims = newClaimBook(nil)
			s.claims.take("dev1", "claude", "h", "")
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
		}, `{}`, nil, claude("h")},
		{"the only listener", func(s *Server) {
			s.flags.listen("claude", "a")
			s.flags.saw("claude", "b", "dev1")
		}, `{}`, nil, claude("a")},
		{"of several listeners, the last to call about the target", func(s *Server) {
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
			s.flags.saw("claude", "a", "dev2")
			s.flags.saw("claude", "b", "dev1")
		}, `{}`, nil, claude("b")},
		{"past a holder with no session", func(s *Server) {
			s.claims = newClaimBook(nil)
			s.claims.take("dev1", "claude", "", "")
			s.flags.listen("claude", "a")
		}, `{}`, nil, claude("a")},
		{"not a listener with no session, as the only one", func(s *Server) {
			s.flags.listen("claude", "")
			s.flags.saw("claude", "b", "dev1")
		}, `{}`, nil, claude("b")},
		{"not the poster", func(s *Server) {
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
			s.flags.saw("claude", "c", "dev1")
		}, `{}`, map[string]string{HeaderAgent: "claude", HeaderSession: "d"}, claude("c")},
		{"not a caller that sent no agent or session", func(s *Server) {
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
			s.flags.saw("claude", "b", "dev1")
			s.flags.saw("", "", "dev1") // the viewer or the Mac app
		}, `{}`, nil, claude("b")},
		{"the holder, for an interrupt", func(s *Server) {
			s.claims = newClaimBook(nil)
			s.claims.take("dev1", "claude", "h", "")
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
		}, `{"kind":"interrupt"}`, nil, claude("h")},
		{"nobody for an interrupt, which still goes", func(s *Server) {
			s.flags.listen("claude", "a")
			s.flags.listen("claude", "b")
		}, `{"kind":"interrupt"}`, nil, nil},
		{"nobody when sent to a session", func(s *Server) {
			s.flags.listen("claude", "a")
		}, `{"to":{"agent":"claude","session":"b"}}`, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newFlagServer(t)
			s.flags = newFlagStore()
			tc.setup(s)
			w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", tc.body, tc.poster)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", w.Code, w.Body)
			}
			f := decodeFlag(t, w.Body.Bytes())
			if (f.For == nil) != (tc.want == nil) || (f.For != nil && *f.For != *tc.want) {
				t.Errorf("for = %+v, want %+v", f.For, tc.want)
			}
		})
	}
}

func TestFlagListSaysTheServerPicksFor(t *testing.T) {
	s, _ := newFlagServer(t)
	var got FlagsResponse
	json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags", "", nil).Body.Bytes(), &got)
	if !got.PicksFor {
		t.Errorf("picksFor = false; loupe mcp would push every flag to every session")
	}
}

func TestAFlagWithNobodyToGoToIsRefused(t *testing.T) {
	s, _ := newFlagServer(t)
	s.flags = newFlagStore()
	s.flags.listen("claude", "a")
	s.flags.listen("claude", "b")
	w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"badge clipped"}`, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var e ErrorResponse
	json.Unmarshal(w.Body.Bytes(), &e)
	if e.Code != ErrCodeToRequired || len(e.Listeners) != 2 {
		t.Errorf("error = %+v, want toRequired listing a and b", e)
	}
	if ids := flagIDs(t, s); len(ids) != 0 {
		t.Errorf("flags = %v, want the refused one not kept", ids)
	}
	w = serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"note":"badge clipped","to":{"agent":"claude","session":"b"}}`, nil)
	if w.Code != http.StatusOK {
		t.Errorf("sent again to b: status = %d: %s", w.Code, w.Body)
	}
}

func TestFlagListenersNameWhoAFlagWouldGoTo(t *testing.T) {
	s, _ := newFlagServer(t)
	s.flags = newFlagStore()
	get := func(hdr map[string]string) *FlagRecipient {
		var got FlagListenersResponse
		json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags/listeners?target=dev1", "", hdr).Body.Bytes(), &got)
		return got.Pick
	}
	if p := get(nil); p != nil {
		t.Errorf("pick = %+v with nobody about, want none", p)
	}
	s.flags.saw("claude", "b", "dev1")
	if p := get(nil); p == nil || p.Session != "b" {
		t.Errorf("pick = %+v, want b, which drove dev1", p)
	}
	if p := get(map[string]string{HeaderAgent: "claude", HeaderSession: "b"}); p != nil {
		t.Errorf("pick asked by b = %+v, want none: b's own flag does not go back to b", p)
	}
}

func TestAnInterruptsEndPicksWhoeverDroveSinceItBegan(t *testing.T) {
	s, _ := newFlagServer(t)
	s.flags = newFlagStore()
	req := httptest.NewRequest(http.MethodPost, "/api/input?target=dev1", nil)
	w := serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	if f := decodeFlag(t, w.Body.Bytes()); w.Code != http.StatusOK || f.For != nil {
		t.Fatalf("status = %d, for = %+v; want 200 and nobody", w.Code, f.For)
	}
	if r := s.mayAct(req, "dev1", "tap", inputCaller{agent: "claude", session: "a"}); r == nil || r.Code != ErrCodeInterrupted {
		t.Fatalf("tap = %+v; want interrupted though nobody was picked", r)
	}
	w = serveOn(s, http.MethodPost, "/api/flags/end?id=1", `{"note":"look"}`, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("end with a note for nobody: status = %d: %s", w.Code, w.Body)
	}
	if f := s.flagView(1); f == nil || !f.Watching {
		t.Fatalf("flag = %+v, want still open after the refused end", f)
	}
	s.flags.saw("claude", "b", "dev1")
	w = serveOn(s, http.MethodPost, "/api/flags/end?id=1", `{"note":"look"}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("end: status = %d: %s", w.Code, w.Body)
	}
	if f := decodeFlag(t, w.Body.Bytes()); f.For == nil || f.For.Session != "b" || f.Note != "look" {
		t.Errorf("ended flag for = %+v, note %q; want b and the note", f.For, f.Note)
	}
}

func TestCancellingAnInterruptNobodyWasPickedForEndsIt(t *testing.T) {
	s, _ := newFlagServer(t)
	s.flags = newFlagStore()
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"kind":"interrupt"}`, nil)
	w := serveOn(s, http.MethodPost, "/api/flags/end?id=1", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel: status = %d: %s", w.Code, w.Body)
	}
	if f := decodeFlag(t, w.Body.Bytes()); f.Watching || f.For != nil {
		t.Errorf("flag = %+v, want ended for nobody", f)
	}
}

func TestRegionNodesPicksWhatTheBoxCoversInReadingOrder(t *testing.T) {
	ui := []*target.Node{{Class: "Window", Bounds: [4]int{0, 0, 1000, 2000}, Children: []*target.Node{
		{Class: "StaticText", Text: "Title", Bounds: [4]int{100, 100, 400, 160}},
		{Class: "Button", Desc: "Menu", Bounds: [4]int{20, 110, 80, 150}},
		{Class: "Cell", Text: "Row", Bounds: [4]int{0, 500, 1000, 600}},
		{Class: "Group", Bounds: [4]int{0, 80, 1000, 200}}, // no label
	}}}
	got := regionNodes(ui, &FlagRect{X: 0, Y: 90, Width: 500, Height: 80})
	if len(got) != 2 || got[0].Text != "Title" || got[0].Class != "StaticText" || got[1].Desc != "Menu" {
		t.Errorf("covered = %+v, want Title then Menu", got)
	}

	// A box inside one big row names the row.
	got = regionNodes(ui, &FlagRect{X: 400, Y: 520, Width: 50, Height: 50})
	if len(got) != 1 || got[0].Text != "Row" {
		t.Errorf("inside a row = %+v, want Row", got)
	}
	if got := regionNodes(ui, nil); got != nil {
		t.Errorf("no region = %+v", got)
	}
}

func TestFlagListKeepsTheRegionNodes(t *testing.T) {
	s, _ := newFlagServer(t)
	serveOn(s, http.MethodPost, "/api/flags?target=dev1", `{"region":[0,0,1,0.5]}`, nil)
	// The nodes come with the start screen, captured after the post answers.
	s.flags.awaitStart(context.Background(), 1, 5*time.Second)
	var list FlagsResponse
	if err := json.Unmarshal(serveOn(s, http.MethodGet, "/api/flags", "", nil).Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Flags) != 1 || len(list.Flags[0].RegionNodes) != 1 || list.Flags[0].RegionNodes[0].Text != "Send" {
		t.Errorf("list = %+v", list.Flags)
	}
}

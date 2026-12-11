package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
)

// pushTarget is a Pusher that keeps what it was handed.
type pushTarget struct {
	stubTarget
	err        error
	calls      int
	gotBundle  string
	gotPayload []byte
}

func (f *pushTarget) Push(ctx context.Context, bundle string, payload []byte) error {
	f.calls++
	f.gotBundle, f.gotPayload = bundle, append([]byte(nil), payload...)
	return f.err
}

const pushPath = "/api/push?target=stub&package=com.example.app"
const apnsBody = `{"aps":{"alert":{"title":"loupe","body":"hi"},"mutable-content":1},"extra":"a&b"}`

func pushServer(t *testing.T, f *pushTarget) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(f)
	return &Server{mgr: m, token: "secret", claims: newClaimBook(nil)}
}

func TestPushSendsThePayloadAsItCame(t *testing.T) {
	f := &pushTarget{}
	s := pushServer(t, f)
	w := serveOn(s, http.MethodPost, pushPath, apnsBody, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d %s; want 200", w.Code, w.Body)
	}
	if string(f.gotPayload) != apnsBody || f.gotBundle != "com.example.app" {
		t.Errorf("target got %q for %q; want the body untouched for com.example.app", f.gotPayload, f.gotBundle)
	}
	var resp PushResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Target != "stub" || resp.Package != "com.example.app" || resp.Bytes != len(apnsBody) {
		t.Errorf("response %s; want ok, stub, com.example.app, %d bytes", w.Body, len(apnsBody))
	}
}

func TestPushIs501OffASimulator(t *testing.T) {
	w := serveAgent(t, &stubTarget{}, http.MethodPost, pushPath, strings.NewReader(apnsBody))
	if w.Code != http.StatusNotImplemented || errBody(t, w).Code != ErrCodeUnsupported {
		t.Errorf("status %d %s; want 501 unsupported", w.Code, w.Body)
	}
}

func TestPushNeedsABundleID(t *testing.T) {
	for _, pkg := range []string{"", "a b", "x;rm -rf /", "$(id)", strings.Repeat("a", 256)} {
		f := &pushTarget{}
		s := pushServer(t, f)
		w := serveOn(s, http.MethodPost, "/api/push?target=stub&package="+url.QueryEscape(pkg), apnsBody, nil)
		if w.Code != http.StatusBadRequest || f.calls != 0 {
			t.Errorf("package %q: status %d, target called %d times; want 400 and no call", pkg, w.Code, f.calls)
		}
	}
}

func TestPushSizeLimit(t *testing.T) {
	pad := func(n int) string {
		head, tail := `{"aps":{"alert":"`, `"}}`
		return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
	}
	f := &pushTarget{}
	w := serveOn(pushServer(t, f), http.MethodPost, pushPath, pad(maxPushBytes), nil)
	if w.Code != http.StatusOK || f.calls != 1 {
		t.Fatalf("4096 bytes: status %d, calls %d; want 200 and one call: %s", w.Code, f.calls, w.Body)
	}

	f = &pushTarget{}
	w = serveOn(pushServer(t, f), http.MethodPost, pushPath, pad(maxPushBytes+1), nil)
	if w.Code != http.StatusRequestEntityTooLarge || f.calls != 0 {
		t.Errorf("4097 bytes: status %d, calls %d; want 413 and no call", w.Code, f.calls)
	}

	// Without a Content-Length the limit is found while reading.
	f = &pushTarget{}
	w = serveAgent(t, f, http.MethodPost, pushPath, struct{ *strings.Reader }{strings.NewReader(pad(maxPushBytes + 1))})
	if w.Code != http.StatusRequestEntityTooLarge || f.calls != 0 {
		t.Errorf("chunked 4097 bytes: status %d, calls %d; want 413 and no call", w.Code, f.calls)
	}
}

func TestPushRefusesWhatIsNotAnAPNsPayload(t *testing.T) {
	const sentinel = "SENTINEL-payload-text"
	for _, c := range []struct{ name, body, want string }{
		{"empty", "", "empty body; send the APNs payload as JSON"},
		{"array", `["` + sentinel + `"]`, "payload is not a JSON object"},
		{"string", `"` + sentinel + `"`, "payload is not a JSON object"},
		{"truncated", `{"` + sentinel, "payload is not a JSON object"},
		{"null", `null`, "payload is not a JSON object"},
		{"no aps", `{"a":"` + sentinel + `"}`, `payload has no "aps" object`},
		{"aps not an object", `{"aps":"` + sentinel + `"}`, `payload has no "aps" object`},
		{"trailing", `{"aps":{}} ` + sentinel, "payload is not a JSON object"},
	} {
		f := &pushTarget{}
		w := serveOn(pushServer(t, f), http.MethodPost, pushPath, c.body, nil)
		if w.Code != http.StatusBadRequest || f.calls != 0 {
			t.Errorf("%s: status %d, calls %d; want 400 and no call", c.name, w.Code, f.calls)
			continue
		}
		if got := errBody(t, w).Error; got != c.want {
			t.Errorf("%s: error %q; want %q", c.name, got, c.want)
		}
		if strings.Contains(w.Body.String(), sentinel) {
			t.Errorf("%s: response quotes the payload: %s", c.name, w.Body)
		}
	}
}

// heldPushSession has a person driving the target: a touch from a viewer.
func heldPushSession(t *testing.T, f *pushTarget) (*Server, uint64) {
	t.Helper()
	s := pushServer(t, f)
	sess, err := s.mgr.Acquire(t.Context(), "stub")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	id, _ := sess.AddViewer()
	_ = sess.ViewerTouch(id, session.TouchEvent{Action: 0, PointerID: 1})
	_ = sess.ViewerTouch(id, session.TouchEvent{Action: 1, PointerID: 1})
	return s, id
}

func TestPushIsHeldWhileAPersonDrives(t *testing.T) {
	f := &pushTarget{}
	s, id := heldPushSession(t, f)
	w := serveOn(s, http.MethodPost, pushPath, apnsBody, map[string]string{HeaderAgent: "claude"})
	if w.Code != http.StatusConflict || f.calls != 0 {
		t.Fatalf("agent: status %d, calls %d; want 409 and no push: %s", w.Code, f.calls, w.Body)
	}
	if e := errBody(t, w); e.Code != ErrCodeHumanHeld || e.RetryAfterMs <= 0 {
		t.Errorf("agent: %+v; want humanHeld with retryAfterMs", e)
	}
	w = serveOn(s, http.MethodPost, pushPath, apnsBody, map[string]string{HeaderViewer: strconv.FormatUint(id, 10)})
	if w.Code != http.StatusOK || f.calls != 1 {
		t.Fatalf("viewer: status %d, calls %d; want 200 and one push: %s", w.Code, f.calls, w.Body)
	}
}

func TestPushIsRefusedUnderAnotherSessionsClaim(t *testing.T) {
	f := &pushTarget{}
	s := pushServer(t, f)
	a := map[string]string{HeaderAgent: "claude", HeaderSession: "local_a"}
	b := map[string]string{HeaderAgent: "claude", HeaderSession: "local_b"}
	if rec := claimReq(s, http.MethodPost, "target=stub", "", a); rec.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body)
	}
	w := serveOn(s, http.MethodPost, pushPath, apnsBody, b)
	e := errBody(t, w)
	if w.Code != http.StatusConflict || e.Code != ErrCodeClaimed || e.Claim == nil || f.calls != 0 {
		t.Fatalf("other session: status %d %+v, calls %d; want 409 claimedBy naming the claim and no push", w.Code, e, f.calls)
	}
	if w := serveOn(s, http.MethodPost, pushPath, apnsBody, a); w.Code != http.StatusOK || f.calls != 1 {
		t.Errorf("holder: status %d, calls %d; want 200 and one push: %s", w.Code, f.calls, w.Body)
	}
}

// A body that can never be delivered is a 400 under a hold too: a 409 would
// send the agent to retry something no retry fixes.
func TestPushChecksThePayloadBeforeTheHold(t *testing.T) {
	f := &pushTarget{}
	s, _ := heldPushSession(t, f)
	w := serveOn(s, http.MethodPost, pushPath, `{"alert":"x"}`, map[string]string{HeaderAgent: "claude"})
	if w.Code != http.StatusBadRequest || f.calls != 0 {
		t.Fatalf("status %d, calls %d; want 400 and no push: %s", w.Code, f.calls, w.Body)
	}
}

func TestPushOfAMissingAppIs404(t *testing.T) {
	f := &pushTarget{err: fmt.Errorf("%w: com.example.app", target.ErrAppNotInstalled)}
	w := serveOn(pushServer(t, f), http.MethodPost, pushPath, apnsBody, nil)
	if w.Code != http.StatusNotFound || errBody(t, w).Code != ErrCodeNotInstalled {
		t.Errorf("status %d %s; want 404 notInstalled", w.Code, w.Body)
	}
}

func TestPushDeviceFailureIs502(t *testing.T) {
	f := &pushTarget{err: errors.New("simctl push: Unable to find the device")}
	w := serveOn(pushServer(t, f), http.MethodPost, pushPath, apnsBody, nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "Unable to find the device") {
		t.Errorf("status %d %s; want 502 naming the cause", w.Code, w.Body)
	}

	f = &pushTarget{err: fmt.Errorf("simctl push: %w", context.DeadlineExceeded)}
	w = serveOn(pushServer(t, f), http.MethodPost, pushPath, apnsBody, nil)
	if w.Code != http.StatusBadGateway || errBody(t, w).Error != "simctl push: timed out after 10s" {
		t.Errorf("timeout: status %d %s; want 502 timed out after 10s", w.Code, w.Body)
	}

	f = &pushTarget{err: fmt.Errorf("app lookup: %w", context.DeadlineExceeded)}
	w = serveOn(pushServer(t, f), http.MethodPost, pushPath, apnsBody, nil)
	if w.Code != http.StatusBadGateway || errBody(t, w).Error != "app lookup: timed out after 10s" {
		t.Errorf("probe timeout: status %d %s; want 502 app lookup: timed out after 10s", w.Code, w.Body)
	}
}

func TestPushTraceLeavesOutThePayload(t *testing.T) {
	const sentinel = "SENTINEL-payload-text"
	for _, c := range []struct {
		outcome string
		err     error
	}{
		{"ok", nil},
		{"error", errors.New("simctl push: bad payload " + sentinel)},
	} {
		path := filepath.Join(t.TempDir(), "trace.jsonl")
		tw, err := trace.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		f := &pushTarget{err: c.err}
		s := pushServer(t, f)
		s.trace = tw
		body := `{"aps":{"alert":"` + sentinel + `"}}`
		serveOn(s, http.MethodPost, pushPath, body, map[string]string{HeaderAgent: "claude"})
		tw.Close()

		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), sentinel) {
			t.Errorf("%s: the trace holds the payload: %s", c.outcome, b)
		}
		var recs []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("%s: trace line %q: %v", c.outcome, line, err)
			}
			if rec["action"] == "push" {
				recs = append(recs, rec)
			}
		}
		if len(recs) != 1 {
			t.Fatalf("%s: %d push records in %s; want 1", c.outcome, len(recs), b)
		}
		rec := recs[0]
		if _, has := rec["err"]; has {
			t.Errorf("%s: record has an err key: %v", c.outcome, rec)
		}
		if rec["package"] != "com.example.app" || rec["bytes"] != float64(len(body)) || rec["outcome"] != c.outcome {
			t.Errorf("%s: record %v; want package, %d bytes and that outcome", c.outcome, rec, len(body))
		}
	}
}

// curl -d sends application/x-www-form-urlencoded; the body must still arrive.
func TestPushIgnoresContentType(t *testing.T) {
	f := &pushTarget{}
	s := pushServer(t, f)
	w := serveOn(s, http.MethodPost, pushPath, apnsBody, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if w.Code != http.StatusOK || string(f.gotPayload) != apnsBody {
		t.Errorf("status %d, target got %q; want 200 and the body whole", w.Code, f.gotPayload)
	}
}

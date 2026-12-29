package httpapi

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/quicdial"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/trace"
	"github.com/quic-go/quic-go"
)

// shareTarget is a synthetic device whose stream counts the touches that
// reach it, and which answers a screenshot.
type shareTarget struct {
	id      string
	touches *atomic.Int32
}

func (f *shareTarget) ID() string        { return f.id }
func (f *shareTarget) Kind() target.Kind { return target.KindSynthetic }
func (f *shareTarget) Label() string     { return f.id }
func (f *shareTarget) Open(ctx context.Context, opts target.Options) (target.Stream, error) {
	return &shareStream{stubStream: stubStream{frames: make(chan target.Frame)}, touches: f.touches}, nil
}
func (f *shareTarget) Screenshot(ctx context.Context) ([]byte, error) {
	return []byte("\x89PNG\r\n\x1a\n"), nil
}

type shareStream struct {
	stubStream
	touches *atomic.Int32
}

func (s *shareStream) Touch(target.Touch) error { s.touches.Add(1); return nil }

type shareFixture struct {
	s       *Server
	h       http.Handler
	touches *atomic.Int32
	trace   string
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	m := NewManager(target.Options{})
	touches := &atomic.Int32{}
	m.Register(&shareTarget{id: "dev", touches: touches})
	m.Register(&shareTarget{id: "other", touches: &atomic.Int32{}})
	tracePath := filepath.Join(t.TempDir(), "trace.jsonl")
	tw, err := trace.Open(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })
	s := &Server{mgr: m, token: "secret", claims: newClaimBook(nil), trace: tw}
	if err := s.SetSessionsPath(filepath.Join(t.TempDir(), "sessions.json")); err != nil {
		t.Fatal(err)
	}
	return &shareFixture{s: s, h: s.Handler(), touches: touches, trace: tracePath}
}

func (f *shareFixture) create(t *testing.T, body string) ShareResponse {
	t.Helper()
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/shares", body: body, auth: master})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/shares %s = %d %s", body, rec.Code, rec.Body)
	}
	return decode[ShareResponse](t, rec)
}

func isOutsideScope(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), errOutsideScope)
}

func TestShareCreateIsTheMasterTokensAlone(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	if sh.Perm != pairing.PermControl || !strings.HasPrefix(sh.ID, pairing.SharePrefix) ||
		!strings.HasPrefix(sh.AgentToken, pairing.SessionPrefix) || sh.Code == "" || sh.CodeID == "" {
		t.Fatalf("share = %+v", sh)
	}
	if d := time.Until(sh.NotAfter); d < 59*time.Minute || d > time.Hour {
		t.Fatalf("default deadline in %v, want 1h", d)
	}
	plain := pairBearer(t, f.h, mintCode(t, f.h, master, `{"canPair":true}`).Code)
	for name, c := range map[string]call{
		"no credential":   {method: http.MethodPost, path: "/api/shares", body: `{"target":"dev"}`},
		"canPair session": {method: http.MethodPost, path: "/api/shares", body: `{"target":"dev"}`, auth: "Bearer " + plain.Token},
		"list by session": {method: http.MethodGet, path: "/api/shares", auth: "Bearer " + plain.Token},
	} {
		if rec := pdo(f.h, c); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/shares", body: `{"target":"dev"}`, auth: "Bearer " + sh.AgentToken}); !isOutsideScope(rec) {
		t.Errorf("a share minting a share: %d %s", rec.Code, rec.Body)
	}
	for body, want := range map[string]int{
		`{"target":"nope"}`:                   http.StatusNotFound,
		`{}`:                                  http.StatusBadRequest,
		`{"target":"dev","perm":"admin"}`:     http.StatusBadRequest,
		`{"target":"dev","ttlSeconds":86401}`: http.StatusBadRequest,
		`{"target":"dev","ttlSeconds":-1}`:    http.StatusBadRequest,
		`{"target":"dev","ttlSeconds":86400}`: http.StatusCreated,
		`{"target":"dev","perm":"view"}`:      http.StatusCreated,
	} {
		if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/shares", body: body, auth: master}); rec.Code != want {
			t.Errorf("%s: %d %s, want %d", body, rec.Code, rec.Body, want)
		}
	}
	list := decode[[]ShareInfo](t, pdo(f.h, call{method: http.MethodGet, path: "/api/shares", auth: master}))
	if len(list) != 3 {
		t.Fatalf("listed %d shares, want 3", len(list))
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), sh.AgentToken) || strings.Contains(string(raw), sh.Code) {
		t.Fatal("GET /api/shares carries a credential")
	}
}

// probe stands in for every handler, so the allowlist is checked against the
// whole route table without running a handler that would touch a device.
func probeHandler(reached *credential, path *string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = credOf(r)
		*path = r.URL.RequestURI()
		w.WriteHeader(http.StatusTeapot)
	})
}

var shareAllowed = map[string]bool{
	"GET /healthz": true, "GET /api/version": true, "GET /api/auth": true, "POST /api/pair": true,
	"GET /api/targets": true, "GET /ws": true, "GET /wt": true, "CONNECT /wt": true,
	"GET /api/screenshot": true, "GET /api/ui": true, "GET /api/frame": true, "GET /api/frame/asset": true,
	"POST /api/input": true, "POST /api/sequence": true, "POST /api/control/release": true,
	"GET /api/claims": true, "POST /api/claims": true, "DELETE /api/claims": true,
	"GET /api/preview": true,
	// Static, like the client's files. A share's tunnel does not carry it.
	"GET /pair": true,
}

var shareControlOnly = map[string]bool{
	"POST /api/input": true, "POST /api/sequence": true, "POST /api/control/release": true,
	"GET /api/claims": true, "POST /api/claims": true, "DELETE /api/claims": true,
}

func TestShareAllowlistAgainstEveryRoute(t *testing.T) {
	f := newShareFixture(t)
	ctl := f.create(t, `{"target":"dev","agent":true}`)
	view := f.create(t, `{"target":"dev","perm":"view","agent":true}`)
	var reached credential
	var uri string
	h := f.s.authed(probeHandler(&reached, &uri))
	for _, rt := range Routes() {
		key := rt.Method + " " + rt.Path
		for _, sh := range []ShareResponse{ctl, view} {
			for _, bound := range []bool{false, true} {
				reached = credential{}
				hdr := map[string]string{}
				if bound {
					hdr[HeaderShare] = sh.ID
				}
				rec := pdo(h, call{method: rt.Method, path: rt.Path, auth: "Bearer " + sh.AgentToken, header: hdr})
				want := shareAllowed[key] && (sh.Perm == pairing.PermControl || !shareControlOnly[key])
				got := rec.Code == http.StatusTeapot
				if got != want {
					t.Errorf("%s perm=%s bound=%v: status %d %s, want reached=%v", key, sh.Perm, bound, rec.Code, rec.Body, want)
				}
				if !got && !isOutsideScope(rec) {
					t.Errorf("%s perm=%s: refused with %d %s, want 403 %q", key, sh.Perm, rec.Code, rec.Body, errOutsideScope)
				}
				if got && scopedTargetRoute(rt.Path) && !strings.Contains(uri, "target=dev") {
					t.Errorf("%s: target not filled in: %s", key, uri)
				}
			}
		}
		// The master token reaches every route, as before. /healthz and
		// /pair are answered before any credential is read, for every caller.
		reached = credential{}
		wantCred := credMaster
		if rt.Path == "/healthz" || rt.Path == PairPagePath {
			wantCred = credNone
		}
		if rec := pdo(h, call{method: rt.Method, path: rt.Path, auth: master}); rec.Code != http.StatusTeapot || reached.method != wantCred {
			t.Errorf("master on %s: %d, cred %q", key, rec.Code, reached.method)
		}
	}
}

func TestScopedRequestsArePinnedToTheirTarget(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	auth := "Bearer " + sh.AgentToken
	for _, p := range []string{
		"/api/screenshot?target=other", "/api/ui?target=other", "/api/frame?target=other",
		"/api/screenshot?target=dev&target=other", "/api/screenshot?target=DEV",
	} {
		if rec := pdo(f.h, call{method: http.MethodGet, path: p, auth: auth}); !isOutsideScope(rec) {
			t.Errorf("GET %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	for _, p := range []string{"/api/input?target=other", "/api/claims?target=other", "/ws?target=other"} {
		m := http.MethodPost
		if p == "/ws?target=other" {
			m = http.MethodGet
		}
		if rec := pdo(f.h, call{method: m, path: p, auth: auth, body: `{"action":"tap","x":1,"y":1}`}); !isOutsideScope(rec) {
			t.Errorf("%s %s: %d %s", m, p, rec.Code, rec.Body)
		}
	}
	for _, p := range []string{"/api/screenshot?target=dev", "/api/screenshot"} {
		if rec := pdo(f.h, call{method: http.MethodGet, path: p, auth: auth}); rec.Code != http.StatusOK {
			t.Errorf("GET %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	targets := decode[[]TargetInfo](t, pdo(f.h, call{method: http.MethodGet, path: "/api/targets", auth: auth}))
	if len(targets) != 1 || targets[0].ID != "dev" {
		t.Fatalf("scoped /api/targets = %+v, want only dev", targets)
	}
	if all := decode[[]TargetInfo](t, pdo(f.h, call{method: http.MethodGet, path: "/api/targets", auth: master})); len(all) != 2 {
		t.Fatalf("master /api/targets lists %d, want 2", len(all))
	}
	a := decode[AuthResponse](t, pdo(f.h, call{method: http.MethodGet, path: "/api/auth", auth: auth}))
	if a.Method != credSession || a.CanPair || a.Scope == nil || a.Scope.Target != "dev" || a.Scope.Perm != "control" || a.Scope.Share != sh.ID {
		t.Fatalf("scoped /api/auth = %+v scope %+v", a, a.Scope)
	}
}

func TestAViewShareCannotDrive(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","perm":"view","agent":true}`)
	auth := "Bearer " + sh.AgentToken
	for _, c := range []call{
		{method: http.MethodPost, path: "/api/input", body: `{"action":"tap","x":1,"y":1}`},
		{method: http.MethodPost, path: "/api/sequence", body: `{"steps":[{"action":"tap","x":1,"y":1}]}`},
		{method: http.MethodPost, path: "/api/claims"},
		{method: http.MethodGet, path: "/api/claims"},
	} {
		c.auth = auth
		if rec := pdo(f.h, c); !isOutsideScope(rec) {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/screenshot", auth: auth}); rec.Code != http.StatusOK {
		t.Errorf("view share screenshot: %d %s", rec.Code, rec.Body)
	}
}

func TestAControlShareSendsOnlyScreenActions(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	auth := "Bearer " + sh.AgentToken
	for _, body := range []string{
		`{"action":"launch","package":"com.example"}`,
		`{"action":"terminate","package":"com.example"}`,
		`{"action":"openURL","url":"https://example.com"}`,
		`{"action":"reclaim"}`,
		`{"action":"answer","prompt":"p_1","choice":"allow"}`,
	} {
		if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/input", body: body, auth: auth}); !isOutsideScope(rec) {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/sequence", auth: auth,
		body: `{"steps":[{"action":"wait","ms":1},{"action":"launch","package":"com.example"}]}`})
	resp := decode[SequenceResponse](t, rec)
	if rec.Code != http.StatusForbidden || resp.Failed == nil || *resp.Failed != 1 {
		t.Fatalf("sequence with a launch step: %d %s", rec.Code, rec.Body)
	}
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/input", body: `{"action":"wait","ms":1}`, auth: auth}); rec.Code != http.StatusOK {
		t.Fatalf("wait: %d %s", rec.Code, rec.Body)
	}
	// A viewer id that is not this share's stream is refused.
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/control/release", auth: auth,
		header: map[string]string{HeaderViewer: "1"}}); !isOutsideScope(rec) {
		t.Fatalf("release naming another viewer: %d %s", rec.Code, rec.Body)
	}
}

func TestBoundRequestsTakeOnlyThatSharesCredentials(t *testing.T) {
	f := newShareFixture(t)
	a := f.create(t, `{"target":"dev","agent":true}`)
	b := f.create(t, `{"target":"dev","agent":true}`)
	plain := pairBearer(t, f.h, mintCode(t, f.h, master, `{}`).Code)
	bound := map[string]string{HeaderShare: a.ID, "Accept": "text/html"}

	for name, c := range map[string]call{
		"master bearer":       {method: http.MethodGet, path: "/api/targets", auth: master},
		"master cookie":       {method: http.MethodGet, path: "/api/targets", cookie: &http.Cookie{Name: tokenCookie, Value: "secret"}},
		"master query":        {method: http.MethodGet, path: "/?token=secret"},
		"master query on api": {method: http.MethodGet, path: "/api/targets?token=secret"},
		"unscoped session":    {method: http.MethodGet, path: "/api/targets", auth: "Bearer " + plain.Token},
		"other share":         {method: http.MethodGet, path: "/api/targets", auth: "Bearer " + b.AgentToken},
		"nothing":             {method: http.MethodGet, path: "/"},
	} {
		c.header = bound
		rec := pdo(f.h, c)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", name, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "<form") {
			t.Errorf("%s: served the token prompt through a share", name)
		}
		for _, sc := range rec.Result().Cookies() {
			if sc.Name == tokenCookie {
				t.Errorf("%s: set the master cookie through a share", name)
			}
		}
	}
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/targets", auth: "Bearer " + a.AgentToken, header: bound}); rec.Code != http.StatusOK {
		t.Fatalf("own token: %d %s", rec.Code, rec.Body)
	}
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/healthz", header: bound}); rec.Code != http.StatusOK {
		t.Fatalf("healthz: %d", rec.Code)
	}
	if got := decode[AuthResponse](t, pdo(f.h, call{method: http.MethodGet, path: "/api/auth", header: bound})); got.Method != credNone {
		t.Fatalf("bound /api/auth with nothing = %+v", got)
	}
	// The manifest hands its start URL the token only for a master caller;
	// through a share it never sees one.
	rec := pdo(f.h, call{method: http.MethodGet, path: manifestPath, header: bound,
		cookie: &http.Cookie{Name: tokenCookie, Value: "secret"}})
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("manifest through a share carries the master token: %s", rec.Body)
	}
	// Owner behaviour without the header is unchanged.
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/sessions", auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("master without a share header: %d", rec.Code)
	}
}

func TestBoundPairRedeemsOnlyThisSharesBrowserCode(t *testing.T) {
	f := newShareFixture(t)
	a := f.create(t, `{"target":"dev","ttlSeconds":600}`)
	b := f.create(t, `{"target":"dev"}`)
	plain := mintCode(t, f.h, master, `{}`)
	bound := map[string]string{HeaderShare: a.ID, "CF-Connecting-IP": "203.0.113.7"}
	pair := func(code, kind string) *httptest.ResponseRecorder {
		return pdo(f.h, call{method: http.MethodPost, path: "/api/pair", header: bound, remote: "127.0.0.1:5555",
			body: `{"code":"` + code + `","kind":"` + kind + `"}`})
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"other share's code": pair(b.Code, "browser"),
		"unscoped code":      pair(plain.Code, "browser"),
		"own code as bearer": pair(a.Code, "bearer"),
	} {
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	rec := pair(a.Code, "browser")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("own code: %d %s", rec.Code, rec.Body)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.MaxAge > 600 || cookie.MaxAge < 590 {
		t.Fatalf("session cookie = %+v, want HttpOnly ending with the share", cookie)
	}
	got := decode[AuthResponse](t, pdo(f.h, call{method: http.MethodGet, path: "/api/auth", header: bound, cookie: cookie}))
	if got.Scope == nil || got.Scope.Share != a.ID {
		t.Fatalf("auth after redeem = %+v", got)
	}
	if rec := pair(a.Code, "browser"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second redeem: %d", rec.Code)
	}
	// The refused codes were not spent.
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/pair", body: `{"code":"` + plain.Code + `","kind":"bearer"}`}); rec.Code != http.StatusCreated {
		t.Fatalf("plain code after a bound refusal: %d %s", rec.Code, rec.Body)
	}
	// Five bad codes from one tunnel caller do not lock out another.
	for i := 0; i < 5; i++ {
		pair("AAAA-AAAA-AAAA", "browser")
	}
	bound["CF-Connecting-IP"] = "198.51.100.9"
	if rec := pair(b.Code, "browser"); rec.Code == http.StatusTooManyRequests {
		t.Fatal("one tunnel caller's failures limited another")
	}
}

func TestScopedClaimsAreTheSharesAndEndWithIt(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	auth := "Bearer " + sh.AgentToken
	owner := map[string]string{HeaderAgent: "owner", HeaderSession: "owner"}
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims?target=other", auth: master, header: owner}); rec.Code != http.StatusOK {
		t.Fatalf("owner claim on other: %d %s", rec.Code, rec.Body)
	}
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims", auth: auth, body: `{"session":"owner"}`,
		header: map[string]string{HeaderSession: "owner", HeaderAgent: "remote"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("share claim: %d %s", rec.Code, rec.Body)
	}
	if got := decode[ClaimInfo](t, rec); got.Target != "dev" || got.Session != sh.ID {
		t.Fatalf("share claim = %+v, want dev held as %s", got, sh.ID)
	}
	list := decode[[]ClaimInfo](t, pdo(f.h, call{method: http.MethodGet, path: "/api/claims", auth: auth}))
	if len(list) != 1 || list[0].Target != "dev" {
		t.Fatalf("scoped claim list = %+v, want only dev", list)
	}
	// The claim is the share's, not the session the body or header named:
	// the owner's session cannot release it unforced.
	if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/claims?target=dev", auth: master,
		header: owner}); rec.Code != http.StatusConflict {
		t.Fatalf("owner's unforced release of the share's claim: %d", rec.Code)
	}
	if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	for _, c := range decode[[]ClaimInfo](t, pdo(f.h, call{method: http.MethodGet, path: "/api/claims", auth: master})) {
		if c.Target == "dev" {
			t.Fatalf("the share's claim outlived the share: %+v", c)
		}
	}
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/screenshot", auth: auth}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after revoke: %d", rec.Code)
	}
}

func TestShareForceIsStrippedForTheShare(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	owner := map[string]string{HeaderAgent: "owner", HeaderSession: "owner"}
	if rec := pdo(f.h, call{method: http.MethodPost, path: "/api/claims?target=dev", auth: master, header: owner}); rec.Code != http.StatusOK {
		t.Fatalf("owner claim: %d %s", rec.Code, rec.Body)
	}
	if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/claims?target=dev&force=1", auth: "Bearer " + sh.AgentToken}); rec.Code != http.StatusConflict {
		t.Fatalf("share force-release of the owner's claim: %d %s", rec.Code, rec.Body)
	}
}

// wsOpen dials /ws with an Authorization and returns the reader past the
// upgrade, or the status line when the upgrade was refused.
func wsOpen(t *testing.T, addr, query, auth string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(c, "GET /ws?"+query+" HTTP/1.1\r\nHost: x\r\nAuthorization: "+auth+"\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(c)
	status, _ := br.ReadString('\n')
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	return c, br, status
}

// wsFrame reads one server frame's payload.
func wsFrame(br *bufio.Reader) (op byte, payload []byte, err error) {
	hdr := make([]byte, 2)
	if _, err = io.ReadFull(br, hdr); err != nil {
		return 0, nil, err
	}
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		b := make([]byte, 2)
		if _, err = io.ReadFull(br, b); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b))
	case 127:
		b := make([]byte, 8)
		if _, err = io.ReadFull(br, b); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(b)
	}
	payload = make([]byte, n)
	_, err = io.ReadFull(br, payload)
	return hdr[0] & 0x0f, payload, err
}

// wsUntilEnded reads frames until MsgEnded, and then until the connection
// closes, and returns MsgEnded's body and when it closed.
func wsUntilEnded(t *testing.T, br *bufio.Reader) (ended string, closedAt time.Time) {
	t.Helper()
	for {
		op, p, err := wsFrame(br)
		if err != nil {
			return ended, time.Now()
		}
		if op == 0x8 { // close frame
			continue
		}
		if len(p) > 0 && p[0] == session.MsgEnded {
			ended = string(p[1:])
		}
	}
}

func wsFirst(t *testing.T, br *bufio.Reader) byte {
	t.Helper()
	_, p, err := wsFrame(br)
	if err != nil || len(p) == 0 {
		t.Fatalf("first frame: %v", err)
	}
	return p[0]
}

func TestAShareStreamEndsWithinTwoSecondsOfARevoke(t *testing.T) {
	for _, via := range []string{"sessions", "shares"} {
		t.Run(via, func(t *testing.T) {
			f := newShareFixture(t)
			sh := f.create(t, `{"target":"dev","agent":true}`)
			srv := httptest.NewServer(f.h)
			defer srv.Close()
			// No target: the scoped one is filled in.
			_, br, status := wsOpen(t, srv.Listener.Addr().String(), "", "Bearer "+sh.AgentToken)
			if !strings.Contains(status, "101") {
				t.Fatalf("status %q", status)
			}
			if b := wsFirst(t, br); b != session.MsgInit {
				t.Fatalf("first byte %#x, want MsgInit", b)
			}
			waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })
			began := time.Now()
			if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/" + via + "/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
				t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
			}
			ended, closed := wsUntilEnded(t, br)
			if ended != `{"reason":"shareEnded"}` {
				t.Fatalf("ended body %q", ended)
			}
			if d := closed.Sub(began); d > 2*time.Second {
				t.Fatalf("stream closed %v after the revoke, want under 2s", d)
			}
			if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/ui", auth: "Bearer " + sh.AgentToken}); rec.Code != http.StatusUnauthorized {
				t.Fatalf("token after revoke: %d", rec.Code)
			}
			waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 0 })
		})
	}
}

func TestAShareStreamEndsAtTheDeadline(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true,"ttlSeconds":1}`)
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	_, br, status := wsOpen(t, srv.Listener.Addr().String(), "target=dev", "Bearer "+sh.AgentToken)
	if !strings.Contains(status, "101") {
		t.Fatalf("status %q", status)
	}
	ended, closed := wsUntilEnded(t, br)
	if ended != `{"reason":"shareEnded"}` {
		t.Fatalf("ended body %q", ended)
	}
	if late := closed.Sub(sh.NotAfter); late > 2*time.Second {
		t.Fatalf("stream closed %v after the deadline, want under 2s", late)
	}
	if rec := pdo(f.h, call{method: http.MethodGet, path: "/api/ui", auth: "Bearer " + sh.AgentToken}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token after the deadline: %d", rec.Code)
	}
}

func TestAnUnscopedStreamIsUntouchedByAShareEnding(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	ownerConn, ownerBR, _ := wsOpen(t, addr, "target=dev", master)
	if b := wsFirst(t, ownerBR); b != session.MsgInit {
		t.Fatalf("owner first byte %#x", b)
	}
	_, shareBR, _ := wsOpen(t, addr, "target=dev", "Bearer "+sh.AgentToken)
	if b := wsFirst(t, shareBR); b != session.MsgInit {
		t.Fatalf("share first byte %#x", b)
	}
	pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
	if ended, _ := wsUntilEnded(t, shareBR); ended == "" {
		t.Fatal("share stream did not end")
	}
	// The owner's stream reads on: a stats tick arrives each second.
	_ = ownerConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, p, err := wsFrame(ownerBR)
		if err != nil {
			t.Fatalf("owner stream ended with the share: %v", err)
		}
		if len(p) > 0 && p[0] == session.MsgEnded {
			t.Fatalf("owner stream sent MsgEnded %s", p[1:])
		}
		if len(p) > 0 && p[0] == session.MsgStats {
			return
		}
	}
}

func waitShare(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 3s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// scriptConn hands the viewer loop a fixed list of client messages, then
// waits to be closed, and records the control messages it is sent.
type scriptConn struct {
	recordingConn
	mu2  sync.Mutex
	msgs [][]byte
}

func (c *scriptConn) Recv() ([]byte, error) {
	c.mu2.Lock()
	if len(c.msgs) > 0 {
		m := c.msgs[0]
		c.msgs = c.msgs[1:]
		c.mu2.Unlock()
		return m, nil
	}
	c.mu2.Unlock()
	<-c.closed
	return nil, io.EOF
}

func touchMsg() []byte {
	b := make([]byte, 16)
	b[0] = session.MsgTouch
	b[1] = 0 // down
	return b
}

func TestAScopedViewerIsHeldToItsPermissionOnTheStream(t *testing.T) {
	for _, perm := range []string{pairing.PermView, pairing.PermControl} {
		t.Run(perm, func(t *testing.T) {
			f := newShareFixture(t)
			sh := f.create(t, `{"target":"dev","agent":true,"perm":"`+perm+`"}`)
			row, ok := f.s.pairing.Authenticate(sh.AgentToken)
			if !ok {
				t.Fatal("agent token")
			}
			sess, err := f.s.mgr.Acquire(t.Context(), "dev")
			if err != nil {
				t.Fatal(err)
			}
			conn := &scriptConn{
				recordingConn: recordingConn{fakeConn: fakeConn{name: "script"}, closed: make(chan struct{})},
				msgs:          [][]byte{touchMsg(), {session.MsgTakeOver}},
			}
			done := make(chan struct{})
			go func() {
				f.s.serveViewerFor(credential{method: credSession, session: &row}, "dev", sess, conn,
					session.ViewerOptions{Local: true, Acks: true})
				close(done)
			}()
			waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })
			var vid uint64
			f.s.shares.mu.Lock()
			for c := range f.s.shares.conns {
				vid = c.viewer.Load()
			}
			f.s.shares.mu.Unlock()
			waitShare(t, func() bool { return vid != 0 })
			if _, local := sess.ViewerFlow(vid); local {
				t.Fatal("a share's viewer was taken as Local")
			}
			// What the owner sees and the share must not.
			sess.PublishEvent(session.Event{Kind: "text", Text: "owner typed this"})
			time.Sleep(200 * time.Millisecond)
			want := int32(0)
			if perm == pairing.PermControl {
				want = 1
			}
			if got := f.touches.Load(); got != want {
				t.Fatalf("touches reaching the device = %d, want %d", got, want)
			}
			pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("viewer still running after the revoke")
			}
			ev := conn.snapshot()
			for _, e := range ev {
				if e == fmt.Sprintf("ctl:%#x", session.MsgEvent) || e == fmt.Sprintf("ctl:%#x", session.MsgClipboard) {
					t.Fatalf("a share's viewer was sent %s: %v", e, ev)
				}
			}
			if !contains(ev, fmt.Sprintf("ctl:%#x", session.MsgEnded)) || !contains(ev, fmt.Sprintf("reason:%d:%s", wtEnded, session.EndedShareEnded)) {
				t.Fatalf("events %v, want MsgEnded and close reason shareEnded", ev)
			}
		})
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// quicOpenThrough dials ServeQUIC with an open message and returns the
// application error the server closed with, if any, within a second.
func quicOpenThrough(t *testing.T, s *Server, open session.QUICOpen) *quic.ApplicationError {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{testCert(t)}, NextProtos: []string{session.QUICALPN},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		qc, err := ln.Accept(ctx)
		if err == nil {
			s.ServeQUIC(qc)
		}
	}()
	client, err := quicdial.DialAddr(ctx, ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{session.QUICALPN}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseWithError(0, "")
	st, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(open)
	if _, err := st.Write(append([]byte{session.QUICStreamControl}, wtFrameControl(b)...)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.Context().Done():
	case <-time.After(time.Second):
		return nil
	}
	var ae *quic.ApplicationError
	if errors.As(context.Cause(client.Context()), &ae) {
		return ae
	}
	return nil
}

func TestQUICHoldsAShareTokenToItsTarget(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	ae := quicOpenThrough(t, f.s, session.QUICOpen{Target: "other", Token: sh.AgentToken})
	if ae == nil || uint64(ae.ErrorCode) != session.QUICCloseUnauthorized || ae.ErrorMessage != errOutsideScope {
		t.Fatalf("other target over QUIC: %v", ae)
	}
	if ae := quicOpenThrough(t, f.s, session.QUICOpen{Target: "dev", Token: sh.AgentToken}); ae != nil {
		t.Fatalf("own target over QUIC closed: %v", ae)
	}
}

func TestShareCredentialsNeverReachTheTraceOrSessionsJSON(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	bound := map[string]string{HeaderShare: sh.ID}
	pdo(f.h, call{method: http.MethodPost, path: "/api/pair", header: bound, body: `{"code":"` + sh.Code + `","kind":"browser"}`})
	pdo(f.h, call{method: http.MethodGet, path: "/api/targets?token=secret", header: bound})
	pdo(f.h, call{method: http.MethodGet, path: "/api/install", auth: "Bearer " + sh.AgentToken})
	pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master})
	_ = f.s.trace.Close()
	b, err := os.ReadFile(f.trace)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret", sh.Code, sh.AgentToken, strings.TrimPrefix(sh.AgentToken, "lsn_")} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the trace holds %q", secret)
		}
	}
	for _, op := range []string{`"op":"create"`, `"op":"refused"`, `"op":"end"`} {
		if !strings.Contains(string(b), op) {
			t.Errorf("trace lacks %s:\n%s", op, b)
		}
	}
}

// TestARawQUICShareStreamEndsWithinTwoSecondsOfARevoke holds a share's raw
// QUIC stream open, revokes the share, and wants the connection closed with
// QUICCloseEnded and the reason shareEnded inside 2s.
func TestARawQUICShareStreamEndsWithinTwoSecondsOfARevoke(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ln, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{testCert(t)}, NextProtos: []string{session.QUICALPN},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if qc, err := ln.Accept(ctx); err == nil {
			f.s.ServeQUIC(qc)
		}
	}()
	client, err := quicdial.DialAddr(ctx, ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{session.QUICALPN}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseWithError(0, "")
	st, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(session.QUICOpen{Target: "dev", Token: sh.AgentToken})
	if _, err := st.Write(append([]byte{session.QUICStreamControl}, wtFrameControl(b)...)); err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, st) // keep the control stream drained
	waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 1 })

	began := time.Now()
	if rec := pdo(f.h, call{method: http.MethodDelete, path: "/api/shares/" + sh.ID, auth: master}); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-client.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("raw QUIC connection still open 2s after the revoke")
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("closed %v after the revoke", d)
	}
	var ae *quic.ApplicationError
	if !errors.As(context.Cause(client.Context()), &ae) || uint64(ae.ErrorCode) != session.QUICCloseEnded || ae.ErrorMessage != session.EndedShareEnded {
		t.Fatalf("close: %v, want code %d %q", context.Cause(client.Context()), session.QUICCloseEnded, session.EndedShareEnded)
	}
	waitShare(t, func() bool { return f.s.shares.open(sh.ID) == 0 })
}

// TestAStartupReleasesTheClaimsOfSharesThatEndedWhileDown stands in for a
// restart: a claim held under a share id the store no longer has a live share
// for is released, and a live share's claim is kept.
func TestAStartupReleasesTheClaimsOfSharesThatEndedWhileDown(t *testing.T) {
	f := newShareFixture(t)
	sh := f.create(t, `{"target":"dev","agent":true}`)
	if _, _, err := f.s.claims.take("dev", "share", sh.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.claims.take("other", "share", "shr_gone", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.claims.take("x", "claude", "sess-1", ""); err != nil {
		t.Fatal(err)
	}
	f.s.armLiveShares()
	if !f.s.claims.has("dev") {
		t.Error("a live share's claim was released at startup")
	}
	if f.s.claims.has("other") {
		t.Error("a dead share's claim survived startup")
	}
	if !f.s.claims.has("x") {
		t.Error("an unscoped claim was released at startup")
	}
}

// TestAPeersDeviceCannotBeShared: a device on another loupe server is that
// server's to share, so creating a share for it is refused.
func TestAPeersDeviceCannotBeShared(t *testing.T) {
	f := newShareFixture(t)
	pt := target.NewPeerTarget("mini", "rec", target.KindDevice, "Rec", nil, nil)
	f.s.mgr.Register(pt)
	rec := pdo(f.h, call{method: http.MethodPost, path: "/api/shares", body: `{"target":"` + pt.ID() + `"}`, auth: master})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "another loupe server") {
		t.Fatalf("share a peer's device: %d %s", rec.Code, rec.Body)
	}
	if n := len(f.s.pairing.Shares()); n != 0 {
		t.Fatalf("%d shares after a refused create", n)
	}
}
